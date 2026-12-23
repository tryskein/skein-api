#!/usr/bin/env python3
"""Tests of the ledger of deliveries (runner/ledger.py): matrix rows #45 to
#50 — one accepted delivery per addressee and event with one authoritative
outcome under the attempt order of P-11, the recovery of an attempt whose
owner died, the addressee rule ("Addressee and check", item 5), the
classes of outcomes (R-6), the limits and the rate window, the deferred
journal tail (P-12).

Two monitors are two Ledger objects of the same user directory; a monitor
that dies is a forked process killed with SIGKILL at a named step. The
clock of the ledger is a virtual one.

Run on its own: python3 internal/handler/assets/runner_tests/ledger_test.py
Standard library of Python 3.6 only.
"""

import errno
import functools
import hashlib
import json
import os
import subprocess
import shutil
import signal
import sys
import tempfile
import threading
import time
import types
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402

RUNNER = harness.load_runner()
SERVER = "https://skein.example"
QUEUED = "queued"
UNKNOWN = "unknown"
REFUSED = "refused-before-send"


def addr(channel, value, **qualifiers):
    return RUNNER.Address(channel, value, tuple(sorted(qualifiers.items())))


def ident(addresses=(), process=None, inherited=()):
    return RUNNER.Identity(process, list(addresses), list(inherited), None)


def ev(eid, session="sess-1"):
    return {"id": eid, "session": session}


class Clock(object):
    def __init__(self, t=1000000.0):
        self.t = t

    def __call__(self):
        return self.t


class Base(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="skein-ledger-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.env = {"HOME": self.root, "XDG_STATE_HOME": os.path.join(self.root, "state")}
        self.clock = Clock()

    def ledger(self, monitor, identity, server=SERVER):
        return RUNNER.Ledger(server, monitor, identity, env=self.env, clock=self.clock)

    def attempts_dir(self):
        return os.path.join(RUNNER.ledger_dir(self.env), RUNNER.ATTEMPTS_DIR_NAME)

    def attempt_files(self):
        try:
            return os.listdir(self.attempts_dir())
        except OSError:
            return []

    def deliver(self, ledger, events, channel="c1", outcome=QUEUED):
        """One whole attempt: begin, a call, the outcome, the release.
        Returns the Decision; None calls when nothing was published."""
        d = ledger.begin([ev(e) if not isinstance(e, dict) else e for e in events], channel)
        if d.attempt is not None:
            d.attempt.note_call()
            d.attempt.finish(outcome)
            d.attempt.release()
        return d


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class AttemptLockTest(Base):
    """Review finding C5 of wave 7: an attempt lock is held only by a
    published attempt (P-11 step 6: the lock goes with its attempt). A
    begin that ends in an exception leaves no lock, no open descriptor and
    no file behind."""

    def open_fds(self):
        return set(os.listdir("/proc/self/fd")) if os.path.isdir("/proc/self/fd") else None

    def test_a_ledger_change_holds_the_lock_in_the_user_state_directory(self):
        ledger = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        lock_path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER.LEDGER_LOCK_NAME)
        save = ledger._save

        def save_while_locked(doc):
            with self.assertRaises(RUNNER.LockBusy):
                with RUNNER._FileLock(lock_path, blocking=False):
                    pass
            return save(doc)

        with mock.patch.object(ledger, "_save", side_effect=save_while_locked):
            self.assertEqual(self.deliver(ledger, ["locked"]).published, ["locked"])
        self.assertEqual(ledger.outcome_of("locked")[0], QUEUED)

    def test_releasing_a_lock_closes_its_descriptor_once(self):
        lock = RUNNER._FileLock(os.path.join(self.root, "fixture.lock"))
        fd = lock.fd
        self.addCleanup(os.close, fd)
        close = mock.Mock()
        with mock.patch.object(RUNNER, "os", mock.Mock(wraps=os, close=close)):
            lock.release()
            lock.release()
        close.assert_called_once_with(fd)

    def test_a_lock_file_stays_private_and_a_symbolic_link_is_refused(self):
        path = os.path.join(self.root, "owned.lock")
        original_umask = os.umask(0)
        try:
            with RUNNER._FileLock(path):
                self.assertEqual(os.stat(path).st_mode & 0o777, 0o600)
        finally:
            os.umask(original_umask)
        link = os.path.join(self.root, "linked.lock")
        os.symlink(path, link)
        with self.assertRaises(RUNNER.LedgerUnavailable):
            with RUNNER._FileLock(link):
                pass

    def test_a_lock_without_a_nofollow_flag_still_respects_create_and_supports_io(self):
        path = os.path.join(self.root, "fixture.lock")

        class PortableOS(object):
            def __getattr__(self, name):
                if name == "O_NOFOLLOW":
                    raise AttributeError(name)
                return getattr(os, name)

        with mock.patch.object(RUNNER, "os", PortableOS()):
            with self.assertRaises(FileNotFoundError):
                with RUNNER._FileLock(path, create=False):
                    pass
            self.assertFalse(os.path.exists(path))
            with RUNNER._FileLock(path) as lock:
                os.write(lock.fd, b"kept")
                os.lseek(lock.fd, 0, os.SEEK_SET)
                self.assertEqual(os.read(lock.fd, 4), b"kept")

    def test_a_failure_taking_the_lock_closes_its_descriptor(self):
        path = os.path.join(self.root, "fixture.lock")
        for failure, expected, reason in (
                (OSError(errno.EIO, "cannot lock fixture"), RUNNER.LedgerUnavailable, "cannot lock fixture"),
                (RUNNER.PlatformRefusal("unsupported", path), RUNNER.LedgerUnavailable, "unsupported"),
                (RUNNER.StopSignal(), RUNNER.StopSignal, None)):
            with self.subTest(failure=type(failure).__name__):
                opened = []

                def refuse(fd, _blocking):
                    opened.append(fd)
                    raise failure

                with mock.patch.object(RUNNER.PosixPlatform, "lock_fd", staticmethod(refuse)):
                    with self.assertRaises(expected) as caught:
                        RUNNER._FileLock(path)
                if reason is not None:
                    self.assertEqual(caught.exception.reason, reason)
                (fd,) = opened
                with self.assertRaises(OSError) as closed:
                    os.fstat(fd)
                self.assertEqual(closed.exception.errno, errno.EBADF)

    def test_a_save_that_fails_releases_the_attempt_lock(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        led.begin([ev("warm")], "c1").attempt.release()
        before = self.open_fds()
        with mock.patch.object(RUNNER.Ledger, "_save", side_effect=RUNNER.LedgerUnavailable("write_failed")):
            for i in range(3):
                with self.assertRaises(RUNNER.LedgerUnavailable):
                    led.begin([ev("e%d" % i)], "c1")
        self.assertEqual(self.attempt_files(), [], "attempt files were left behind")
        if before is not None:
            self.assertEqual(self.open_fds(), before, "descriptors were left open")

    def test_a_full_ledger_releases_the_attempt_lock(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        with mock.patch.object(RUNNER, "LEDGER_MAX", 0):
            with self.assertRaises(RUNNER.LedgerFull):
                led.begin([ev("e1")], "c1")
        self.assertEqual(self.attempt_files(), [])

    def test_abandoning_a_new_event_frees_its_ledger_slot(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        with mock.patch.object(RUNNER, "LEDGER_MAX", 1):
            first = led.begin([ev("not-sent")], "c1").attempt
            self.assertIsNotNone(first)
            self.addCleanup(first.release)
            first.abandon()
            self.assertTrue(first.settled)
            first.release()

            next_attempt = led.begin([ev("next")], "c1")
            self.assertIsNotNone(next_attempt.attempt)
            self.addCleanup(next_attempt.attempt.release)
            self.assertEqual(next_attempt.published, ["next"])
            next_attempt.attempt.abandon()

    def test_a_signal_at_owner_handover_preserves_only_the_claimed_attempt(self):
        identity = ident([addr("orca", "t-1")])
        led = self.ledger("mon-a", identity)
        other = self.ledger("mon-b", identity)
        for kept, eid in ((False, "before-handover"), (True, "after-handover")):
            with self.subTest(owner_received_attempt=kept):
                class InterruptedOwner(list):
                    def append(self, attempt):
                        if kept:
                            list.append(self, attempt)
                        raise RUNNER.StopSignal()

                owner = InterruptedOwner()
                with self.assertRaises(RUNNER.StopSignal):
                    led.begin([ev(eid)], "c1", owner=owner)
                if kept:
                    (attempt,) = owner
                    self.assertIsNotNone(attempt)
                    self.addCleanup(attempt.release)
                    held = other.begin([ev(eid)], "c2")
                    self.assertIsNone(held.attempt)
                    self.assertEqual(held.pending, [eid])
                    attempt.abandon()
                    attempt.release()
                else:
                    self.assertEqual(owner, [])
                    self.assertEqual(self.attempt_files(), [])

                owner = []
                again = other.begin([ev(eid)], "c2", owner=owner)
                self.assertIsNotNone(again.attempt)
                self.addCleanup(again.attempt.release)
                self.assertEqual(again.published, [eid])
                self.assertEqual(again.closed, {})
                (attempt,) = owner
                self.assertIs(attempt, again.attempt)
                attempt.abandon()
                attempt.release()


@unittest.skipUnless(os.name == "posix" and os.path.isdir("/proc/self/fd"), "the POSIX ledger with procfs")
class AttemptFileRaceTest(Base):
    """Review finding 34 of wave 7 (P-11: a "delivering" record is never
    visible without its attempt lock held): an attempt file removed by the
    sweep before it was locked is not the one an attempt publishes."""

    def test_recovery_does_not_wait_for_a_live_attempt(self):
        identity = ident([addr("orca", "task")])
        owner = self.ledger("mon-owner", identity)
        live = owner.begin([ev("held")], "c1").attempt
        self.assertIsNotNone(live)
        self.addCleanup(live.release)
        live_path = os.path.realpath(os.path.join(self.attempts_dir(), live.key))
        real = RUNNER.fcntl.flock

        def flock(fd, operation):
            path = os.readlink("/proc/self/fd/%d" % fd)
            if path == live_path and operation == RUNNER.fcntl.LOCK_EX:
                raise AssertionError("recover would wait for a live attempt while holding the ledger lock")
            return real(fd, operation)

        other = self.ledger("mon-other", identity)
        with mock.patch.object(RUNNER.fcntl, "flock", flock):
            decision = other.begin([ev("held")], "c2")
            self.clock.t += 11
            competing = other.begin([ev("new")], "c2")
        self.assertIsNone(decision.attempt)
        self.assertEqual(decision.pending, ["held"])
        if competing.attempt is not None:
            self.addCleanup(competing.attempt.release)
        self.assertIsNone(competing.attempt)
        self.assertEqual(competing.pending, ["new"])

    def test_an_attempt_file_removed_before_its_lock(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        warm = led.begin([ev("warm")], "c1").attempt
        warm.abandon()
        warm.release()
        real = RUNNER.fcntl.flock
        removed = []

        def flock(fd, op):
            path = os.readlink("/proc/self/fd/%d" % fd)
            if not removed and os.path.dirname(path) == os.path.realpath(self.attempts_dir()):
                os.remove(path)    # the sweep, between open and flock
                removed.append(path)
            return real(fd, op)

        with mock.patch.object(RUNNER.fcntl, "flock", flock):
            d = led.begin([ev("e1")], "c1")
        self.assertTrue(removed)
        self.assertTrue(os.path.exists(os.path.join(self.attempts_dir(), d.attempt.key)),
                        "the published attempt has no file")
        d.attempt.abandon()
        d.attempt.release()

    def test_recovery_does_not_create_a_file_for_a_missing_attempt(self):
        identity = ident([addr("orca", "task")])
        owner = self.ledger("mon-owner", identity)
        attempt = owner.begin([ev("orphan")], "c1").attempt
        path = os.path.join(self.attempts_dir(), attempt.key)
        attempt.release()
        self.assertFalse(os.path.exists(path))
        real_open = os.open

        def open_without_recreating(name, flags, *args, **kwargs):
            if name == path:
                self.assertFalse(flags & os.O_CREAT, "recovery tried to recreate the missing attempt")
            return real_open(name, flags, *args, **kwargs)

        other = self.ledger("mon-other", identity)
        with mock.patch.object(os, "open", open_without_recreating):
            decision = other.begin([ev("orphan")], "c2")
        self.assertEqual(decision.closed, {"orphan": UNKNOWN})

    def test_recovery_closes_an_orphan_whose_saved_attempt_key_is_missing(self):
        identity = ident([addr("orca", "task")])
        owner = self.ledger("mon-owner", identity)
        attempt = owner.begin([ev("orphan")], "c1").attempt
        attempt.release()

        def forget_attempt_key(entry):
            del entry["events"]["orphan"]["delivering"]["attempt"]

        owner._change(forget_attempt_key)
        other = self.ledger("mon-other", identity)
        self.assertEqual(other.begin([ev("orphan")], "c2").closed, {"orphan": UNKNOWN})

    def test_a_withdrawal_is_marked_and_read_without_positional_calls(self):
        # Windows has neither os.pwrite nor os.pread.
        identity = ident([addr("orca", "t-1")])
        attempt = self.ledger("mon-a", identity).begin([ev("e")], "c1").attempt
        self.addCleanup(attempt.release)
        other = self.ledger("mon-b", identity)
        with mock.patch.object(os, "pwrite"), mock.patch.object(os, "pread"):
            del os.pwrite, os.pread
            with mock.patch.object(attempt.ledger, "_change", side_effect=RUNNER.LedgerUnavailable("write_failed")):
                with self.assertRaises(RUNNER.LedgerUnavailable):
                    attempt.abandon()
            # The lock is still the attempt's.
            self.assertEqual(other.begin([ev("e")], "c1").pending, ["e"])
            attempt.release()
            recovered = other.begin([ev("e")], "c1")
        if recovered.attempt is not None:
            self.addCleanup(recovered.attempt.release)
        self.assertEqual((recovered.recovered, recovered.closed), (["e"], {}))

    def test_a_withdrawn_reservation_recovers_the_confirmed_window_after_a_merge(self):
        first_addr, other_addr = addr("orca", "first"), addr("orca", "other")
        first = self.ledger("mon-first", ident([first_addr]))
        self.deliver(first, ["delivered"])
        confirmed = first.begin([ev("blocked")], "c1")
        self.assertIsNotNone(confirmed.wait_until)
        self.clock.t += 1
        other = self.ledger("mon-other", ident([other_addr]))
        attempt = other.begin([ev("withdrawn")], "c2").attempt
        self.addCleanup(attempt.release)
        bridge = self.ledger("mon-bridge", ident([first_addr, other_addr]))
        bridge.record(["bridge"], "own-echo")

        with mock.patch.object(other, "_change", side_effect=RUNNER.LedgerUnavailable("write_failed")):
            with self.assertRaises(RUNNER.LedgerUnavailable):
                attempt.abandon()
        attempt.release()

        recovered = bridge.begin([ev("withdrawn")], "c2")
        if recovered.attempt is not None:
            self.addCleanup(recovered.attempt.release)
        self.assertEqual(recovered.recovered, ["withdrawn"])
        self.assertEqual(recovered.closed, {})
        self.assertIsNone(recovered.attempt)
        self.assertEqual(recovered.wait_until, confirmed.wait_until)


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class RecordLimitTest(Base):
    """Review finding 17 of wave 7 (P-11: an addressee holds at most 10 000
    records younger than 24 h; a full ledger is unavailable): an outcome
    without a call keeps to the limit too, and old records make room."""

    def test_an_outcome_without_a_call_keeps_to_the_limit(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        with mock.patch.object(RUNNER, "LEDGER_MAX", 3):
            led.record(["u1", "u2", "u3"], "does-not-fit")
            with self.assertRaises(RUNNER.LedgerFull):
                led.record(["u4"], "does-not-fit")
            self.clock.t += 24 * 3600 + 1
            led.record(["u4"], "does-not-fit")
        self.assertEqual(led.outcome_of("u1"), (None, None), "a record older than 24 h was kept")
        self.assertEqual(led.outcome_of("u4")[0], "does-not-fit")

    def test_only_distinct_new_events_count_against_the_remaining_capacity(self):
        ledger = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        with mock.patch.object(RUNNER, "LEDGER_MAX", 2):
            with self.assertRaises(RUNNER.LedgerFull):
                ledger.record(["u1", "u2", "u3"], "own-echo")
            ledger.record(["u1", "u2", "u2"], "own-echo")
            ledger.record(["u1"], "does-not-fit")
        self.assertEqual(ledger.outcome_of("u1")[0], "does-not-fit")
        self.assertEqual(ledger.outcome_of("u2")[0], "own-echo")
        self.assertEqual(ledger.outcome_of("u3"), (None, None))

    def test_an_attempt_at_the_retention_boundary_does_not_count_as_a_young_record(self):
        identity = ident([addr("orca", "t-1")])
        owner = self.ledger("mon-owner", identity)
        attempt = owner.begin([ev("held")], "c1").attempt
        self.addCleanup(attempt.release)
        self.clock.t += 24 * 3600

        other = self.ledger("mon-other", identity)
        with mock.patch.object(RUNNER, "LEDGER_MAX", 1):
            other.record(["fresh"], "own-echo")
        self.assertEqual(other.outcome_of("fresh")[0], "own-echo")
        self.assertEqual(other.begin([ev("held")], "c2").pending, ["held"])

    def test_a_saved_live_attempt_without_a_timestamp_leaves_room_for_a_new_record(self):
        identity = ident([addr("orca", "t-1")])
        owner = self.ledger("mon-owner", identity)
        attempt = owner.begin([ev("held")], "c1").attempt
        self.addCleanup(attempt.release)

        def forget_timestamp(entry):
            del entry["events"]["held"]["at"]

        owner._change(forget_timestamp)
        other = self.ledger("mon-other", identity)
        with mock.patch.object(RUNNER, "LEDGER_MAX", 1):
            other.record(["fresh"], "own-echo")
        self.assertEqual(other.outcome_of("fresh")[0], "own-echo")
        self.assertEqual(other.begin([ev("held")], "c2").pending, ["held"])


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class WholeLedgerBoundTest(Base):
    """Review finding 36 of wave 7 (P-11: a record lives at least 24 h):
    records of other addressees older than that and the empty addressees
    go too, so the ledger file does not grow without end."""

    def test_old_records_of_other_addressees_go(self):
        old = self.ledger("mon-old", ident([addr("orca", "t-old")]))
        now = self.ledger("mon-new", ident([addr("orca", "t-new")]))
        self.deliver(old, ["x1", "x2"])
        self.clock.t += 601
        self.deliver(now, ["y0"])
        self.assertEqual(old.outcome_of("x1")[0], QUEUED)
        self.clock.t += 24 * 3600 + 1
        self.deliver(now, ["y1"])
        with open(os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")) as fh:
            doc = json.load(fh)
        ids = [eid for entry in doc["addressees"] for eid in entry["events"]]
        self.assertEqual(ids, ["y1"])
        self.assertEqual(len(doc["addressees"]), 1)


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class ChannelBudgetTest(Base):
    """Review finding 14 of wave 7 (INV-8: at most 4 calls of a channel
    that refuses before send, kept in the ledger so a restart continues
    them): the budget is the channel's - a refusal by the next channel
    does not give the first one its budget back."""

    def test_a_refusal_by_another_channel_keeps_the_first_budget(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        for _ in range(4):
            self.deliver(led, ["e1"], channel="c1", outcome=REFUSED)
            self.clock.t += 121
        self.deliver(led, ["e1"], channel="c2", outcome=REFUSED)
        self.clock.t += 121
        # The restart: the ledger says what c1 already spent.
        d = led.begin([ev("e1")], "c1")
        self.assertEqual(d.attempt.calls, 4)
        d.attempt.abandon()
        d.attempt.release()

    def test_a_restart_preserves_a_legacy_channel_budget(self):
        identity = ident([addr("orca", "t-1")])
        original = self.ledger("mon-a", identity)
        refused_early = original.begin([ev("e0")], "c1").attempt
        self.assertIsNotNone(refused_early)
        self.addCleanup(refused_early.release)
        refused_early.finish(REFUSED)
        refused_early.release()
        first = self.clock.t
        self.deliver(original, ["e1"], outcome=REFUSED)
        self.clock.t += 121
        last = self.clock.t
        self.deliver(original, ["e1"], outcome=REFUSED)
        path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")
        with open(path) as saved:
            doc = json.load(saved)
        (entry,) = doc["addressees"]
        for record in entry["events"].values():
            del record["monitors"]["mon-a"]["budgets"]
        with open(path, "w") as saved:
            json.dump(doc, saved)

        restarted = self.ledger("mon-a", identity)
        self.clock.t += 121
        other = restarted.begin([ev("e1")], "c2").attempt
        self.assertIsNotNone(other)
        self.addCleanup(other.release)
        self.assertEqual((other.calls, other.last_call, other.first_call), (0, None, None))
        other.note_call()
        other.finish(REFUSED)
        other.release()

        retry = restarted.begin([ev("e1")], "c1").attempt
        self.assertIsNotNone(retry)
        self.addCleanup(retry.release)
        self.assertEqual((retry.calls, retry.last_call, retry.first_call), (2, last, first))
        retry.note_call()
        self.assertEqual((retry.calls, retry.last_call, retry.first_call), (3, self.clock.t, first))
        retry.finish(REFUSED)
        retry.release()

        unused = restarted.begin([ev("e0")], "c1").attempt
        self.assertIsNotNone(unused)
        self.addCleanup(unused.release)
        self.assertEqual((unused.calls, unused.last_call, unused.first_call), (0, None, None))
        unused.abandon()
        unused.release()


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class _Series(Base):
    """Deliveries of a series (US-13) for the tests below."""

    def series(self, led):
        for i in range(30):
            d = led.begin([ev("s%d" % i, session="same")], "c1")
            d.attempt.note_call()
            d.attempt.finish(QUEUED)
            d.attempt.release()
            self.clock.t += 10

    def window_after_one(self, led, eid, session):
        d = led.begin([ev(eid, session=session)], "c1")
        d.attempt.note_call()
        d.attempt.finish(QUEUED)
        d.attempt.release()
        t0 = self.clock.t
        self.clock.t = t0 + 11
        d = led.begin([ev(eid + "-next", session=session)], "c1")
        if d.attempt is not None:
            d.attempt.abandon()
            d.attempt.release()
            return 10
        return d.wait_until - t0


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class SeriesEndTest(_Series):
    """Review finding 15 of wave 7 (US-13: a series is 30 deliveries of one
    session within 10 min; it ends with a delivery of another session or
    after 10 min without one; during it the window is 60 s, else 10 s)."""

    def test_a_pause_over_ten_minutes_ends_the_series(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.series(led)
        self.clock.t += 601
        self.assertEqual(self.window_after_one(led, "after-pause", "same"), 10)

    def test_a_series_starts_at_the_inclusive_boundary_and_is_reported_once(self):
        now = self.clock.t
        entry = {"series": {"session": "same", "times": [now] * 29, "long": False}}
        self.assertTrue(RUNNER._note_series(entry, {"same"}, now + 600))
        self.assertFalse(RUNNER._note_series(entry, {"same"}, now + 601))
        self.assertTrue(entry["series"]["long"])

    def test_a_series_window_includes_both_the_oldest_and_newest_delivery(self):
        now = self.clock.t
        entry = {"series": {"session": "same", "times": [now] + [now + 2] * 28, "long": False}}
        self.assertFalse(RUNNER._note_series(entry, {"same"}, now + 601))
        self.assertFalse(entry["series"]["long"])

    def test_a_batch_without_one_known_session_resets_the_series(self):
        now = self.clock.t
        for sessions in (set(), {None}, {"same", "other"}):
            with self.subTest(sessions=sessions):
                entry = {"series": {"session": "same", "times": [now] * 30, "long": True}}
                self.assertFalse(RUNNER._note_series(entry, sessions, now + 60))
                self.assertEqual(entry["series"], {})


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class WindowFromTransferTest(_Series):
    """Review finding 35 of wave 7 (P-11 rate: one delivery per addressee
    per 10 s, 60 s during a series of one session): the window is counted
    from the delivery, and the delivery that makes the series already
    gives 60 s."""

    def test_the_window_runs_from_the_transfer(self):
        a = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        b = self.ledger("mon-b", ident([addr("orca", "t-1")]))
        d = a.begin([ev("e1")], "c1")
        start = self.clock.t
        self.clock.t = start + 15    # a long idle wait before the transfer
        d.attempt.note_call()
        d.attempt.finish(QUEUED)
        d.attempt.release()
        self.clock.t = start + 16
        self.assertEqual(b.begin([ev("e2")], "c1").wait_until, start + 15 + 10)

    def test_the_thirtieth_delivery_gives_the_long_window(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.series(led)
        last = self.clock.t - 10
        d = led.begin([ev("next", session="same")], "c1")
        self.assertIsNone(d.attempt)
        self.assertEqual(d.wait_until, last + 60)

    def test_another_session_ends_the_series(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.series(led)
        self.clock.t += 50
        self.assertEqual(self.window_after_one(led, "other", "another"), 10)

    def test_a_merge_keeps_a_long_series_over_a_newer_short_series(self):
        orca, codex = addr("orca", "task"), addr("codex", "thread")
        a = self.ledger("mon-a", ident([orca]))
        b = self.ledger("mon-b", ident([codex]))
        self.series(a)
        self.assertEqual(self.deliver(b, [ev("newer", "same")]).published, ["newer"])
        self.clock.t += 50

        merged = self.ledger("mon-both", ident([orca, codex]))
        self.assertEqual(self.window_after_one(merged, "next", "same"), 60)

    def test_old_entries_without_events_keep_their_live_window_or_series(self):
        series = self.ledger("mon-series", ident([addr("orca", "in-series")]))
        recent = self.ledger("mon-recent", ident([addr("orca", "recent")]))
        other = self.ledger("mon-other", ident([addr("orca", "other")]))
        self.series(series)
        last_delivery = self.clock.t - 10
        self.clock.t = last_delivery + 600
        self.assertEqual(self.deliver(recent, [ev("finished", session=None)]).published, ["finished"])
        path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")
        with open(path) as saved:
            doc = json.load(saved)
        for entry in doc["addressees"]:
            entry["events"] = {}
        doc["addressees"].append({"events": {}})
        doc["addressees"].append({"events": {}, "window": {"until": self.clock.t}})
        with open(path, "w") as saved:
            json.dump(doc, saved)

        self.assertEqual(self.deliver(other, ["different"]).published, ["different"])
        with open(path) as saved:
            self.assertEqual(len(json.load(saved)["addressees"]), 3)
        waiting = recent.begin([ev("next")], "c1")
        if waiting.attempt is not None:
            self.addCleanup(waiting.attempt.release)
        self.assertIsNone(waiting.attempt)
        self.assertEqual(waiting.wait_until, self.clock.t + 10)
        self.assertEqual(self.window_after_one(series, "continued", "same"), 60)

    def test_a_merged_attempt_that_sends_nothing_preserves_the_window_of_a_delivery(self):
        for case, series_active, merge_first, abandoned in (
                ("equal windows", False, True, False),
                ("longer reservation", True, True, False),
                ("delivery before merge", False, False, False),
                ("abandoned reservation", False, True, True)):
            with self.subTest(case=case):
                orca = addr("orca", "task-" + case)
                codex = addr("codex", "thread-" + case)
                a = self.ledger("mon-a", ident([orca]))
                b = self.ledger("mon-b", ident([codex]))
                merged = self.ledger("mon-merged", ident([orca, codex]))
                if series_active:
                    self.series(a)
                    self.clock.t += 50
                transfer = self.clock.t

                reserved = a.begin([ev("refused", session="same")], "c1").attempt
                delivered = b.begin([ev("queued", session="another")], "c2").attempt
                for attempt in (reserved, delivered):
                    self.assertIsNotNone(attempt)
                    self.addCleanup(attempt.release)
                if not abandoned:
                    reserved.note_call()
                delivered.note_call()
                if merge_first:
                    self.assertIsNone(merged.begin([ev("next")], "c1").attempt)

                delivered.finish(QUEUED)
                delivered.release()
                if not merge_first:
                    self.assertIsNone(merged.begin([ev("next")], "c1").attempt)
                if abandoned:
                    reserved.abandon()
                else:
                    reserved.finish(REFUSED)
                reserved.release()

                blocked = merged.begin([ev("next")], "c1")
                if blocked.attempt is not None:
                    self.addCleanup(blocked.attempt.release)
                self.assertIsNone(blocked.attempt)
                # Successful delivery on the other session uses a 10 s
                # window, including when the reservation was long.
                self.assertEqual(blocked.wait_until, transfer + 10)
                self.clock.t = transfer + 10
                available = merged.begin([ev("next")], "c1")
                self.assertIsNotNone(available.attempt)
                self.addCleanup(available.attempt.release)
                self.assertEqual(available.published, ["next"])

    def test_a_delivery_that_ends_the_merged_series_shortens_its_window(self):
        orca = addr("orca", "t-1")
        codex = addr("codex", "th-9")
        a = self.ledger("mon-a", ident([orca]))
        b = self.ledger("mon-b", ident([codex]))
        merged = self.ledger("mon-merged", ident([orca, codex]))
        self.series(a)
        self.clock.t += 50
        transfer = self.clock.t
        other_session = a.begin([ev("other-session", session="another")], "c1").attempt
        same_session = b.begin([ev("same-session", session="same")], "c2").attempt
        for attempt in (other_session, same_session):
            self.assertIsNotNone(attempt)
            self.addCleanup(attempt.release)
            attempt.note_call()
        self.assertIsNone(merged.begin([ev("next")], "c1").attempt)

        same_session.finish(QUEUED)
        same_session.release()
        other_session.finish(QUEUED)
        other_session.release()

        waiting = merged.begin([ev("next")], "c1")
        if waiting.attempt is not None:
            self.addCleanup(waiting.attempt.release)
        self.assertIsNone(waiting.attempt)
        self.assertEqual(waiting.wait_until, transfer + 10)

    def test_a_delivery_ends_the_merged_series_with_equal_windows_in_either_order(self):
        for confirmed_first in (True, False):
            with self.subTest(confirmed_first=confirmed_first):
                orca = addr("orca", "task-%s" % confirmed_first)
                codex = addr("codex", "thread-%s" % confirmed_first)
                a = self.ledger("mon-a", ident([orca]))
                b = self.ledger("mon-b", ident([codex]))
                merged = self.ledger("mon-merged", ident([orca, codex]))
                self.series(a)
                self.series(b)
                self.clock.t += 50
                transfer = self.clock.t

                if confirmed_first:
                    self.assertEqual(self.deliver(a, [ev("same-session", "same")]).published, ["same-session"])
                other = b.begin([ev("other-session", "another")], "c2").attempt
                self.assertIsNotNone(other)
                self.addCleanup(other.release)
                other.note_call()
                if not confirmed_first:
                    self.assertEqual(self.deliver(a, [ev("same-session", "same")]).published, ["same-session"])

                blocked = merged.begin([ev("next")], "c1")
                self.assertIsNone(blocked.attempt)
                self.assertEqual(blocked.wait_until, transfer + 60)
                other.finish(QUEUED)
                other.release()

                blocked = merged.begin([ev("next")], "c1")
                self.assertIsNone(blocked.attempt)
                self.assertEqual(blocked.wait_until, transfer + 10)
                self.clock.t = transfer + 10
                available = merged.begin([ev("next")], "c1")
                self.assertIsNotNone(available.attempt)
                self.addCleanup(available.attempt.release)
                self.assertEqual(available.published, ["next"])


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class BatchHistoryTest(Base):
    """Review finding 16 of wave 7 (INV-8 per event: at most 4 calls within
    the idle window from its own first call): an event without calls is
    not carried by an attempt with another event's four calls."""

    def test_a_new_event_is_not_carried_by_a_spent_budget(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        for _ in range(3):
            self.deliver(led, ["old"], outcome=REFUSED)
            self.clock.t += 121
        d = led.begin([ev("old"), ev("new")], "c1")
        self.assertEqual((d.published, d.attempt.calls), (["old"], 3))
        d.attempt.abandon()
        d.attempt.release()
        d = led.begin([ev("new"), ev("old")], "c1")
        self.assertEqual((d.published, d.attempt.calls), (["new"], 0))
        d.attempt.abandon()
        d.attempt.release()

    def test_comparable_call_history_keeps_count_and_both_times(self):
        self.assertEqual(RUNNER._history(None), (0, None, None))
        self.assertEqual(RUNNER._history({"calls": 2, "lastCall": 140, "firstCall": 120}),
                         (2, 140, 120))


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class MergedAttemptsTest(Base):
    """Review finding V6 of wave 7 (INV-1: one accepted delivery per
    addressee and event): two attempts published for two addressees that a
    third identity then merges into one - only the attempt that keeps the
    reservation may make its call."""

    def test_only_the_kept_reservation_calls(self):
        a = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        b = self.ledger("mon-b", ident([addr("codex", "th-9")]))
        da = a.begin([ev("e1")], "c1")
        db = b.begin([ev("e1")], "c2")
        self.assertIsNotNone(da.attempt)
        self.assertIsNotNone(db.attempt)
        for d in (da, db):
            self.addCleanup(d.attempt.release)
        # A third monitor serves both: the two entries are one addressee now.
        c = self.ledger("mon-c", ident([addr("orca", "t-1"), addr("codex", "th-9")]))
        self.clock.t += 11   # past the rate window of 10 s
        # Its begin merges the two entries; while their attempts are in
        # flight it publishes none of its own (the window they hold).
        dc = c.begin([ev("e2")], "c1")
        self.assertIsNone(dc.attempt)
        kept, displaced = [], []
        for d in (da, db):
            try:
                d.attempt.confirm()
            except RUNNER.AttemptLost:
                displaced.append(d.attempt)
            else:
                kept.append(d.attempt)
        self.assertEqual((len(kept), len(displaced)), (1, 1))
        (loser,) = displaced
        (winner,) = kept
        with self.assertRaises(RUNNER.AttemptLost):
            loser.note_call()
        loser.abandon()
        loser.release()
        winner.note_call()
        winner.finish(QUEUED)
        winner.release()
        self.assertEqual(c.outcome_of("e1")[0], QUEUED)

    def test_an_outcome_from_a_displaced_attempt_does_not_close_the_event(self):
        orca = addr("orca", "t-1")
        codex = addr("codex", "th-9")
        a = self.ledger("mon-a", ident([orca]))
        b = self.ledger("mon-b", ident([codex]))
        merged = self.ledger("mon-merged", ident([orca, codex]))
        attempts = [led.begin([ev("e1")], "c1").attempt for led in (a, b)]
        for attempt in attempts:
            self.assertIsNotNone(attempt)
            self.addCleanup(attempt.release)
            attempt.note_call()

        # Both calls started before the identities merged. One reservation
        # is displaced while its channel still owes an answer.
        pending = merged.begin([ev("e1")], "c1")
        self.assertEqual(pending.pending, ["e1"])
        kept, displaced = [], []
        for attempt in attempts:
            try:
                attempt.confirm()
            except RUNNER.AttemptLost:
                displaced.append(attempt)
            else:
                kept.append(attempt)
        (winner,) = kept
        (loser,) = displaced
        loser.finish(UNKNOWN)
        loser.release()
        pending = merged.begin([ev("e1")], "c1")
        self.assertIsNone(pending.attempt)
        self.assertEqual(pending.pending, ["e1"])
        self.assertEqual(pending.closed, {})
        winner.finish(QUEUED)
        winner.release()
        self.assertEqual(merged.begin([ev("e1")], "c1").closed, {"e1": QUEUED})


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class OneDeliveryTest(Base):
    """Row #45: attempts of two monitors of one addressee publish one; the
    loser frees its attempt; every competitor at every step of the owner
    sees one outcome and none writes "unknown" while the owner lives; the
    check at publish time is made under ledger.lock."""

    def setUp(self):
        Base.setUp(self)
        self.a = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.b = self.ledger("mon-b", ident([addr("orca", "t-1"), addr("codex", "th-9", home="/h")]))

    def gated(self, ledger):
        """Make ledger wait after step 1 (its attempt file is locked) until
        the returned event is set, before it takes ledger.lock."""
        gate = threading.Event()
        original = ledger._locked

        def locked(wait=None):
            gate.wait(10)
            return original(wait)
        ledger._locked = locked
        return gate

    def begin_in_thread(self, ledger, events, channel):
        out = {}

        def run():
            out["decision"] = ledger.begin([ev(e) for e in events], channel)
        t = threading.Thread(target=run)
        t.start()
        return t, out

    def wait_files(self, n):
        deadline = time.monotonic() + 10
        while len(self.attempt_files()) < n and time.monotonic() < deadline:
            time.sleep(0.01)
        self.assertEqual(len(self.attempt_files()), n)

    def test_two_prepared_attempts_publish_one_even_on_two_channels(self):
        ga, gb = self.gated(self.a), self.gated(self.b)
        ta, oa = self.begin_in_thread(self.a, ["e1"], "orca")
        tb, ob = self.begin_in_thread(self.b, ["e1"], "codex")
        self.wait_files(2)
        ga.set()
        gb.set()
        ta.join(10)
        tb.join(10)
        published = [o["decision"] for o in (oa, ob) if o["decision"].attempt is not None]
        lost = [o["decision"] for o in (oa, ob) if o["decision"].attempt is None]
        self.assertEqual(len(published), 1)
        self.assertEqual(lost[0].pending, ["e1"])
        self.assertEqual(len(self.attempt_files()), 1, "the loser did not free its attempt")
        winner = published[0].attempt
        winner.note_call()
        winner.finish(QUEUED)
        winner.release()
        self.assertEqual(self.attempt_files(), [])
        for led in (self.a, self.b):
            again = led.begin([ev("e1")], "orca")
            self.assertIsNone(again.attempt)
            self.assertEqual(again.closed, {"e1": QUEUED})

    def test_every_competitor_of_a_live_owner_sees_one_outcome(self):
        d = self.a.begin([ev("e1")], "orca")
        attempt = d.attempt
        seen = []
        seen.append(self.b.begin([ev("e1")], "codex"))      # published, before the call
        attempt.note_call()
        seen.append(self.b.begin([ev("e1")], "codex"))      # during the call
        attempt.finish(QUEUED)
        seen.append(self.b.begin([ev("e1")], "codex"))      # outcome written, attempt held
        attempt.release()
        seen.append(self.b.begin([ev("e1")], "codex"))      # released
        for i, dec in enumerate(seen):
            self.assertIsNone(dec.attempt, "step %d" % i)
            self.assertEqual(dec.recovered, [], "step %d" % i)
            self.assertNotIn(UNKNOWN, dec.closed.values(), "step %d" % i)
        self.assertEqual([dec.pending for dec in seen[:2]], [["e1"], ["e1"]])
        self.assertEqual([dec.closed for dec in seen[2:]], [{"e1": QUEUED}, {"e1": QUEUED}])

    def test_publish_rechecks_the_record_of_the_event(self):
        gate = self.gated(self.a)
        t, out = self.begin_in_thread(self.a, ["e1"], "orca")
        self.wait_files(1)
        self.deliver(self.b, ["e1"], "codex")
        gate.set()
        t.join(10)
        self.assertIsNone(out["decision"].attempt)
        self.assertEqual(out["decision"].closed, {"e1": QUEUED})
        self.assertEqual(self.attempt_files(), [])

    def test_publish_rechecks_the_union_of_addresses(self):
        x = self.ledger("mon-x", ident([addr("orca", "x")]))
        y = self.ledger("mon-y", ident([addr("codex", "y")]))
        both = self.ledger("mon-xy", ident([addr("orca", "x"), addr("codex", "y")]))
        self.deliver(x, ["warm"])  # x and y are two addressees so far
        self.deliver(y, ["warm2"])
        self.clock.t += 60
        gate = self.gated(x)
        t, out = self.begin_in_thread(x, ["e1"], "orca")
        self.wait_files(1)
        # A monitor that holds both addresses makes them one addressee and
        # delivers the event first.
        self.deliver(both, ["e1"], "codex")
        gate.set()
        t.join(10)
        self.assertIsNone(out["decision"].attempt)
        self.assertEqual(out["decision"].closed, {"e1": QUEUED})
        self.assertEqual(y.begin([ev("e1")], "codex").closed, {"e1": QUEUED})

    def test_publish_rechecks_the_rate_window(self):
        gate = self.gated(self.a)
        t, out = self.begin_in_thread(self.a, ["e1"], "orca")
        self.wait_files(1)
        self.deliver(self.b, ["e2"], "codex")
        gate.set()
        t.join(10)
        dec = out["decision"]
        self.assertIsNone(dec.attempt)
        self.assertEqual(dec.wait_until, self.clock.t + 10)  # the rate window of 10 s (P-11)
        self.assertEqual(self.attempt_files(), [])


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class DeadOwnerTest(Base):
    """Row #46: the owner of an attempt dies at a step; another monitor of
    the addressee turns "delivering" into "unknown" exactly once, or takes
    the outcome already written. ledger.lock is not held across a call."""

    def owner_dies_at(self, step, identity):
        r, w = os.pipe()
        pid = os.fork()
        if pid == 0:
            try:
                os.close(r)
                led = RUNNER.Ledger(SERVER, "mon-dead", identity, env=self.env, clock=self.clock)
                d = led.begin([ev("e1")], "orca")
                if step >= 2:
                    d.attempt.note_call()
                if step >= 3:
                    d.attempt.finish(QUEUED)
                os.write(w, b"x")
                time.sleep(60)
            finally:
                os._exit(0)
        os.close(w)
        try:
            self.assertEqual(os.read(r, 1), b"x")
        finally:
            os.close(r)
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, 0)

    def test_death_at_each_step(self):
        identity = ident([addr("orca", "t-1")])
        for step, name in ((1, "published"), (2, "calling"), (3, "outcome written")):
            with self.subTest(step=name):
                self.root = tempfile.mkdtemp(prefix="skein-ledger-")
                self.addCleanup(shutil.rmtree, self.root, True)
                self.env = {"HOME": self.root, "XDG_STATE_HOME": os.path.join(self.root, "state")}
                self.owner_dies_at(step, identity)
                self.clock.t += 1
                other = self.ledger("mon-live", identity)
                first = other.begin([ev("e1")], "codex")
                second = other.begin([ev("e1")], "codex")
                self.assertIsNone(first.attempt)
                self.assertIsNone(second.attempt)
                if step < 3:
                    self.assertEqual(first.recovered, ["e1"])
                    self.assertEqual(first.closed, {"e1": UNKNOWN})
                    status, recovered = other.outcome_of("e1")
                    self.assertEqual(status, UNKNOWN)
                    self.assertEqual((recovered["monitor"], recovered["channel"]), ("mon-live", "orca"))
                    self.assertIs(recovered["recovered"], True)
                    self.assertEqual(recovered["at"], self.clock.t)
                    self.clock.t += 24 * 3600 - 0.5
                    other.record(["later"], "own-echo")
                    self.assertEqual(other.outcome_of("e1")[0], UNKNOWN)
                else:
                    self.assertEqual(first.recovered, [])
                    self.assertEqual(first.closed, {"e1": QUEUED})
                self.assertEqual(second.recovered, [])
                self.assertEqual(second.closed, first.closed)

    def test_another_addressee_is_served_while_a_channel_hangs(self):
        hung = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        d = hung.begin([ev("e1")], "orca")
        d.attempt.note_call()   # the call hangs: nothing more from this owner
        self.addCleanup(d.attempt.release)
        other = self.ledger("mon-b", ident([addr("orca", "t-2")]))
        done = {}

        def run():
            done["d"] = self.deliver(other, ["e1"])
        t = threading.Thread(target=run)
        t.start()
        t.join(10)
        self.assertFalse(t.is_alive(), "ledger.lock is held across a call")
        self.assertEqual(done["d"].published, ["e1"])


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class AddresseeTest(Base):
    """Row #47: one addressee by the agent process or by one address with
    all its qualifiers; otherwise two; an inherited address does not join;
    two servers keep two ledgers."""

    def both_publish(self, ia, ib, server_b=SERVER):
        a = self.ledger("mon-a", ia)
        b = self.ledger("mon-b", ib, server=server_b)
        da = self.deliver(a, ["e1"])
        db = b.begin([ev("e1")], "c2")
        return da.published == ["e1"], db.attempt is not None

    def test_one_addressee(self):
        cases = {
            "same agent process": (ident([addr("orca", "x")], process=(41, "s41")),
                                   ident([addr("codex", "y")], process=(41, "s41"))),
            "one address with all qualifiers": (ident([addr("codex", "th", home="/h1"), addr("orca", "o")]),
                                                ident([addr("codex", "th", home="/h1")])),
        }
        for name, (ia, ib) in cases.items():
            with self.subTest(case=name):
                self.setUp()
                self.assertEqual(self.both_publish(ia, ib), (True, False))

    def test_two_addressees(self):
        cases = {
            "one thread under two CODEX_HOME": (ident([addr("codex", "th", CODEX_HOME="/h1")]),
                                                ident([addr("codex", "th", CODEX_HOME="/h2")])),
            "%1 in two multiplexer sessions": (ident([addr("tmux", "%1", session="s1")]),
                                               ident([addr("tmux", "%1", session="s2")])),
            "an inherited address": (ident([addr("codex", "a")], inherited=["orca"]),
                                     ident([addr("codex", "b")], inherited=["orca"])),
        }
        for name, (ia, ib) in cases.items():
            with self.subTest(case=name):
                self.setUp()
                self.assertEqual(self.both_publish(ia, ib), (True, True))

    def test_two_servers_keep_two_deliveries(self):
        same = ident([addr("orca", "x")])
        self.assertEqual(self.both_publish(same, same, server_b="https://other.example"), (True, True))

    def test_a_monitor_without_an_address_or_process_has_its_own_outcomes(self):
        a = self.ledger("mon-a", ident())
        b = self.ledger("mon-b", ident())
        self.assertEqual(self.deliver(a, ["done"], outcome=QUEUED).published, ["done"])
        self.assertEqual(b.outcome_of("done"), (None, None))
        self.assertEqual(self.deliver(b, ["done"], outcome=UNKNOWN).published, ["done"])
        for monitor, ledger, outcome in (("mon-a", a, QUEUED), ("mon-b", b, UNKNOWN)):
            with self.subTest(monitor=monitor):
                actual, record = ledger.outcome_of("done")
                self.assertEqual(actual, outcome)
                self.assertEqual(record["monitor"], monitor)

    def test_a_merge_keeps_both_processes_and_the_first_delivery(self):
        for reorder in (False, True):
            with self.subTest(reordered=reorder):
                self.setUp()
                orca, codex = addr("orca", "task"), addr("codex", "thread")
                first, second = (41, "s41"), (52, "s52")
                a = self.ledger("mon-a", ident([orca], process=first))
                b = self.ledger("mon-b", ident([codex], process=second))
                started = self.clock.t
                self.assertEqual(self.deliver(a, ["shared"]).published, ["shared"])
                self.clock.t += 11
                self.assertEqual(self.deliver(b, ["shared"], outcome=UNKNOWN).published, ["shared"])
                self.clock.t += 11
                if reorder:
                    a.record(["reordered"], "own-echo")

                bridge = self.ledger("mon-bridge", ident([orca, codex]))
                self.assertEqual(self.deliver(bridge, ["bridge"]).published, ["bridge"])
                path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")
                with open(path) as saved:
                    (entry,) = json.load(saved)["addressees"]
                self.assertCountEqual(entry["processes"], [list(first), list(second)])
                self.clock.t = started + 24 * 3600 + 1
                bridge.record(["later"], "own-echo")
                for process in (first, second):
                    reader = self.ledger("mon-reader", ident(process=process))
                    self.assertEqual(reader.outcome_of("shared")[0], QUEUED)
                    self.assertEqual(reader.outcome_of("bridge")[0], QUEUED)

    def test_a_merge_preserves_local_outcomes_for_both_monitors(self):
        orca, codex = addr("orca", "task"), addr("codex", "thread")
        a = self.ledger("mon-a", ident([orca]))
        b = self.ledger("mon-b", ident([codex]))
        a.record(["shared"], "does-not-fit")
        b.record(["shared"], "own-echo")

        bridge = self.ledger("mon-bridge", ident([orca, codex]))
        self.assertEqual(self.deliver(bridge, ["new"]).published, ["new"])
        self.assertEqual(a.outcome_of("shared")[0], "does-not-fit")
        self.assertEqual(b.outcome_of("shared")[0], "own-echo")

    def test_a_legacy_identity_may_omit_one_identity_list(self):
        for missing in ("processes", "addresses"):
            with self.subTest(missing=missing):
                self.setUp()
                identity = ident([addr("orca", "task")], process=(41, "s41"))
                original = self.ledger("mon-original", identity)
                self.assertEqual(self.deliver(original, ["done"]).published, ["done"])
                path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")
                with open(path) as saved:
                    ledger = json.load(saved)
                (entry,) = ledger["addressees"]
                del entry[missing]
                with open(path, "w") as saved:
                    json.dump(ledger, saved)

                other = self.ledger("mon-other", ident([addr("orca", "different")], process=(99, "s99")))
                self.assertEqual(other.outcome_of("done"), (None, None))
                self.assertEqual(self.deliver(other, ["different"]).published, ["different"])
                reopened = self.ledger("mon-reopened", identity)
                decision = reopened.begin([ev("done")], "c1")
                self.assertIsNone(decision.attempt)
                self.assertEqual(decision.closed, {"done": QUEUED})


class RecordMergeTest(unittest.TestCase):

    def test_a_final_outcome_survives_a_merge_with_a_delivery_reservation(self):
        final = {"addressee": {"outcome": QUEUED, "at": 10}, "at": 10}
        reserved = {"delivering": {"attempt": "other-attempt"}, "at": 20}
        for left, right in ((final, reserved), (reserved, final)):
            with self.subTest(left=left):
                merged = RUNNER._merge_record(left, right)
                self.assertEqual(merged, {"addressee": final["addressee"], "at": 20})

    def test_a_live_reservation_survives_a_merge_with_a_monitor_only_outcome(self):
        reserved = {"delivering": {"attempt": "live"}, "at": 10}
        local = {"monitors": {"mon-other": {"outcome": "own-echo"}}, "at": 20}
        for left, right in ((reserved, local), (local, reserved)):
            with self.subTest(left=left):
                self.assertEqual(RUNNER._merge_record(left, right), {
                    "delivering": reserved["delivering"], "monitors": local["monitors"], "at": 20,
                })

    def test_equal_outcome_times_keep_the_first_record(self):
        first = {"addressee": {"outcome": QUEUED, "at": 20}, "at": 20}
        second = {"addressee": {"outcome": UNKNOWN, "at": 20}, "at": 30}
        self.assertEqual(RUNNER._merge_record(first, second), {"addressee": first["addressee"], "at": 30})

    def test_an_old_result_with_no_timestamp_can_still_be_merged(self):
        legacy = {"addressee": {"outcome": UNKNOWN}}
        newer = {"addressee": {"outcome": QUEUED, "at": 1}, "at": 30}
        for left, right in ((legacy, newer), (newer, legacy)):
            with self.subTest(left=left):
                self.assertEqual(RUNNER._merge_record(left, right), {"addressee": legacy["addressee"], "at": 30})

    def test_missing_and_zero_timestamps_are_tied(self):
        unknown_time = {"addressee": {"outcome": UNKNOWN}}
        zero_time = {"addressee": {"outcome": QUEUED, "at": 0}, "at": 0}
        for left, right in ((unknown_time, zero_time), (zero_time, unknown_time)):
            with self.subTest(left=left):
                self.assertEqual(RUNNER._merge_record(left, right), {"addressee": left["addressee"], "at": 0})


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class OutcomeClassTest(Base):
    """Row #48: an outcome for the addressee closes the event for every
    monitor; an outcome for the monitor is marked with it and does not stop
    another monitor; at a restart the ledger, not the state, gives the own
    outcome and the calls already made."""

    def setUp(self):
        Base.setUp(self)
        self.identity = ident([addr("orca", "t-1")])
        self.a = self.ledger("mon-a", self.identity)
        self.b = self.ledger("mon-b", self.identity)

    def test_an_outcome_for_the_addressee_closes_the_event_for_every_monitor(self):
        for outcome in ("queued", "input-written", "input-without-receipt", "turn-started", "unknown",
                        "addressee-gone"):
            with self.subTest(outcome=outcome):
                eid = "e-" + outcome
                self.deliver(self.a, [eid], outcome=outcome)
                self.clock.t += 61
                d = self.b.begin([ev(eid)], "c2")
                self.assertIsNone(d.attempt)
                self.assertEqual(d.closed, {eid: outcome})

    def test_an_outcome_for_the_monitor_does_not_stop_another_monitor(self):
        for outcome in ("refused-before-send", "does-not-fit", "access-lost", "own-echo"):
            with self.subTest(outcome=outcome):
                eid = "e-" + outcome
                if outcome == REFUSED:
                    self.deliver(self.a, [eid], outcome=outcome)
                else:
                    self.a.record([eid], outcome, "c1")
                self.clock.t += 61
                d = self.b.begin([ev(eid)], "c2")
                self.assertEqual(d.published, [eid])
                d.attempt.abandon()
                d.attempt.release()
                if outcome != REFUSED:
                    own = self.a.begin([ev(eid)], "c1")
                    self.assertIsNone(own.attempt)
                    self.assertEqual(own.own[eid]["outcome"], outcome)

    def test_record_keeps_final_and_reserved_events_while_saving_a_new_outcome(self):
        self.deliver(self.a, ["finished"])
        self.clock.t += 61
        decision = self.a.begin([ev("held")], "c1")
        self.assertIsNotNone(decision.attempt)
        self.addCleanup(decision.attempt.release)

        self.b.record(["held", "finished", "new"], "addressee-gone", "c2")

        self.assertEqual(self.b.outcome_of("finished")[0], QUEUED)
        self.assertEqual(self.b.outcome_of("held"), (None, None))
        self.assertEqual(self.b.begin([ev("held")], "c2").pending, ["held"])
        self.assertEqual(self.a.outcome_of("new"), ("addressee-gone", {
            "outcome": "addressee-gone", "monitor": "mon-b", "channel": "c2", "at": self.clock.t,
        }))

    def test_record_keeps_local_outcome_details_without_reporting_a_call(self):
        self.a.record(["mine"], "does-not-fit", "c1")
        self.assertEqual(self.a.outcome_of("mine"), ("does-not-fit", {
            "outcome": "does-not-fit", "channel": "c1", "calls": 0, "lastCall": None, "at": self.clock.t,
        }))
        self.assertEqual(self.b.outcome_of("mine"), (None, None))

    def test_a_refused_attempt_without_a_call_keeps_a_zero_retry_budget(self):
        attempt = self.a.begin([ev("mine")], "c1").attempt
        self.assertIsNotNone(attempt)
        self.addCleanup(attempt.release)
        self.clock.t += 1

        self.assertIs(attempt.finish(REFUSED), False)
        self.assertTrue(attempt.settled)
        attempt.release()

        outcome, record = self.a.outcome_of("mine")
        self.assertEqual(outcome, REFUSED)
        self.assertEqual((record["channel"], record["calls"], record["at"]), ("c1", 0, self.clock.t))
        self.assertEqual(record["budgets"]["c1"], {"calls": 0, "lastCall": None, "firstCall": None})

    def test_finishing_a_reservation_renews_the_outcome_retention(self):
        attempt = self.a.begin([ev("delivered")], "c1").attempt
        self.assertIsNotNone(attempt)
        self.addCleanup(attempt.release)
        attempt.note_call()
        self.clock.t += RUNNER.RETAIN_SEC

        attempt.finish(QUEUED)
        attempt.release()

        self.assertEqual(self.b.outcome_of("delivered"), (QUEUED, {
            "outcome": QUEUED, "monitor": "mon-a", "channel": "c1", "at": self.clock.t,
        }))

    def test_a_restart_reads_its_own_refusal_and_calls_from_the_ledger(self):
        d = self.a.begin([ev("e1")], "c1")
        d.attempt.note_call()
        first = self.clock.t
        self.clock.t += 5
        d.attempt.note_call()
        last = self.clock.t
        d.attempt.finish(REFUSED)
        d.attempt.release()
        # The state never heard of it: a new process of the same monitor.
        restarted = self.ledger("mon-a", self.identity)
        self.assertEqual(restarted.outcome_of("e1")[0], REFUSED)
        self.clock.t += 30
        again = restarted.begin([ev("e1")], "c1")
        self.assertEqual(again.published, ["e1"])
        self.assertEqual(again.attempt.calls, 2)
        self.assertEqual(again.attempt.last_call, last)
        self.assertEqual(again.attempt.first_call, first)
        # The idle deadline may expire before the next call. Closing that
        # reservation as refused keeps the budget already spent.
        again.attempt.finish(REFUSED)
        again.attempt.release()
        resumed = self.ledger("mon-a", self.identity).begin([ev("e1")], "c1")
        self.assertIsNotNone(resumed.attempt)
        self.addCleanup(resumed.attempt.release)
        self.assertEqual(resumed.attempt.calls, 2)
        self.assertEqual(resumed.attempt.last_call, last)
        self.assertEqual(resumed.attempt.first_call, first)

    def test_a_failed_outcome_write_recovers_according_to_the_send_outcome(self):
        for outcome in (REFUSED, QUEUED):
            with self.subTest(outcome=outcome):
                eid = "e-" + outcome
                attempt = self.a.begin([ev(eid)], "c1").attempt
                self.assertIsNotNone(attempt)
                self.addCleanup(attempt.release)
                attempt.note_call()
                with mock.patch.object(self.a, "_save", side_effect=RUNNER.LedgerUnavailable("write_failed")):
                    with self.assertRaises(RUNNER.LedgerUnavailable):
                        attempt.finish(outcome)
                attempt.release()

                recovered = self.b.begin([ev(eid)], "c2")
                if outcome == REFUSED:
                    # Proven refusal freed the reservation and its rate
                    # window. The unchanged clock makes a stale wait visible.
                    self.assertIsNotNone(recovered.attempt)
                    self.addCleanup(recovered.attempt.release)
                    self.assertEqual(recovered.published, [eid])
                    self.assertEqual(recovered.closed, {})
                    recovered.attempt.abandon()
                    recovered.attempt.release()
                else:
                    self.assertIsNone(recovered.attempt)
                    self.assertEqual(recovered.recovered, [eid])
                    self.assertEqual(recovered.closed, {eid: UNKNOWN})
                    again = self.b.begin([ev(eid)], "c2")
                    self.assertEqual(again.recovered, [])
                    self.assertEqual(again.closed, {eid: UNKNOWN})


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class LimitsAndRateTest(Base):
    """Row #49: 10 000 live records per addressee, none younger than 24 h
    pushed out; a ledger that cannot be used sends nothing; one rate window
    per addressee shared by its monitors; a batch takes the window; the
    window of a series of one session is 60 s."""

    def setUp(self):
        Base.setUp(self)
        self.identity = ident([addr("orca", "t-1")])
        self.a = self.ledger("mon-a", self.identity)
        self.b = self.ledger("mon-b", self.identity)

    def test_a_full_ledger_refuses_and_keeps_young_records(self):
        self.a.record(["old-%d" % i for i in range(10000)], "does-not-fit", "c1")
        with self.assertRaises(RUNNER.LedgerFull):
            self.a.begin([ev("new")], "c1")
        self.assertEqual(self.a.outcome_of("old-0")[0], "does-not-fit")
        self.clock.t += 24 * 3600 + 1
        self.assertEqual(self.a.begin([ev("new")], "c1").published, ["new"])

    def test_a_ledger_that_cannot_be_used_refuses(self):
        path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")
        self.deliver(self.a, ["e0"])
        os.remove(path)
        os.mkdir(path)
        with self.assertRaises(RUNNER.LedgerUnavailable):
            self.a.begin([ev("e1")], "c1")

    def test_one_window_per_addressee_shared_by_its_monitors(self):
        start = self.clock.t
        batch = self.deliver(self.a, ["e1", "e2", "e3"])
        self.assertEqual(batch.published, ["e1", "e2", "e3"])
        self.clock.t = start + 5
        for led, eid in ((self.b, "e4"), (self.a, "e5")):
            d = led.begin([ev(eid)], "c1")
            self.assertIsNone(d.attempt)
            self.assertEqual(d.wait_until, start + 10)  # the rate window of 10 s (P-11)
        other = self.ledger("mon-c", ident([addr("orca", "t-2")]))
        self.assertEqual(other.begin([ev("e4")], "c1").published, ["e4"])
        self.clock.t = start + 10
        d = self.b.begin([ev("e4")], "c1")
        self.assertEqual(d.published, ["e4"], "an event of the other monitor was lost")

    def test_a_refusal_gives_the_window_back(self):
        self.deliver(self.a, ["e1"], outcome=REFUSED)
        self.assertEqual(self.b.begin([ev("e2")], "c1").published, ["e2"])

    def test_a_series_of_one_session_widens_the_window(self):
        # US-13: 30 deliveries of one session within 10 min make a series;
        # the window is then 60 s instead of 10 s, and the series is said
        # once (single_session_burst).
        burst = []
        for i in range(30):
            d = self.a.begin([ev("s%d" % i, session="same")], "c1")
            self.assertEqual(d.published, ["s%d" % i], i)
            d.attempt.note_call()
            burst.append(d.attempt.finish(QUEUED))
            d.attempt.release()
            self.clock.t += 10
        self.assertEqual(burst.count(True), 1)
        self.assertTrue(burst[-1])
        last = self.clock.t - 10
        d = self.a.begin([ev("next", session="same")], "c1")
        self.assertEqual(d.wait_until, last + 60)
        self.clock.t = last + 60
        d = self.a.begin([ev("next", session="same")], "c1")
        t0 = self.clock.t
        d.attempt.note_call()
        d.attempt.finish(QUEUED)
        d.attempt.release()
        self.clock.t = t0 + 30
        waiting = self.b.begin([ev("later")], "c1")
        self.assertEqual(waiting.wait_until, t0 + 60)


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class TailTest(Base):
    """Row #50: a deferred tail goes into the journal of its own monitor
    after that monitor stopped; a crash between the append and the removal
    repeats without double lines and a cut last line is restored; a ledger
    directory that takes nothing keeps neither lines nor summary; another
    monitor's start does not depend on a tail; the start appends tails."""

    def setUp(self):
        Base.setUp(self)
        self.token_dir = os.path.join(self.root, "skein-mon-stopped")
        os.mkdir(self.token_dir, 0o700)
        self.journal = RUNNER.Journal(os.path.join(self.token_dir, "token"), "sk-50", env=self.env)

    def lines(self, n=2):
        out = [self.journal.render({"event": "delivery", "status": "access-lost", "notificationId": i},
                                   line_id="line-%d" % i) for i in range(n)]
        out.append(self.journal.render({"event": "summary", "summary": "stopped_journal_unavailable"},
                                       line_id="line-summary"))
        return out

    def journal_ids(self):
        with open(self.journal.path) as fh:
            return [json.loads(line).get("lineId") for line in fh]

    def tails(self):
        try:
            return os.listdir(os.path.join(RUNNER.ledger_dir(self.env), RUNNER.TAILS_DIR_NAME))
        except OSError:
            return []

    def test_the_tail_goes_into_its_own_journal_and_is_removed(self):
        RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        self.assertFalse(os.path.exists(self.journal.path))
        self.assertEqual(RUNNER.append_tails(self.env), 1)
        self.assertEqual(self.journal_ids(), ["line-0", "line-1", "line-summary"])
        self.assertEqual(self.tails(), [])

    def test_a_new_tail_appends_to_storage_from_an_earlier_monitor(self):
        journal = os.path.join(os.path.dirname(self.journal.path), os.fsdecode(b"journal-\xff.jsonl"))
        lines = self.lines()
        directory = os.path.join(RUNNER._ledger_root(self.env), RUNNER.TAILS_DIR_NAME)
        os.mkdir(directory, 0o700)
        earlier_key = hashlib.sha256(os.fsencode(journal)).hexdigest()[:32] + ".json"
        prior = os.path.join(directory, earlier_key)
        data = json.dumps({"journal": journal, "lines": lines[:1]}).encode("utf-8")
        fd = os.open(prior, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)

        RUNNER.defer_lines(journal, lines[1:], self.env)
        self.assertEqual(self.tails(), [earlier_key])
        self.assertEqual(RUNNER.append_tails(self.env), 1)
        self.assertEqual(self.tails(), [])
        with open(journal, encoding="utf-8") as fh:
            self.assertEqual([json.loads(line)["lineId"] for line in fh], ["line-0", "line-1", "line-summary"])

    def test_a_repeat_after_a_crash_writes_no_line_twice_and_restores_a_cut_line(self):
        lines = self.lines()
        RUNNER.defer_lines(self.journal.path, lines, self.env)
        os.makedirs(os.path.dirname(self.journal.path), 0o700, exist_ok=True)
        fd = os.open(self.journal.path, os.O_WRONLY | os.O_CREAT, 0o600)
        os.write(fd, (lines[0] + "\n" + lines[1][:10]).encode("utf-8"))
        os.close(fd)
        RUNNER.append_tails(self.env)
        self.assertEqual(self.journal_ids(), ["line-0", "line-1", "line-summary"])
        self.assertEqual(self.tails(), [])

    def test_a_repeat_skips_missing_rotations_and_ignores_files_outside_retention(self):
        # Review finding 18 of wave 7: the journal keeps 5 files (P-12, the
        # journal); an earlier append may have rotated it more than once.
        lines = self.lines()
        RUNNER.defer_lines(self.journal.path, lines, self.env)
        os.makedirs(os.path.dirname(self.journal.path), 0o700, exist_ok=True)
        for suffix, text in ((".4", lines[0]), (".2", lines[1]), (".0", lines[2]), ("", "")):
            # Private, as the journal keeps its files.
            fd = os.open(self.journal.path + suffix, os.O_WRONLY | os.O_CREAT, 0o600)
            os.write(fd, (text + "\n" if text else "").encode("utf-8"))
            os.close(fd)
        RUNNER.append_tails(self.env)
        self.assertEqual(self.journal_ids(), ["line-summary"])

    def test_a_corrupt_deferred_tail_is_retained_without_writing_a_journal(self):
        RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        (name,) = self.tails()
        path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER.TAILS_DIR_NAME, name)
        for doc in ([], {"journal": None, "lines": self.lines()},
                    {"journal": self.journal.path, "lines": "not a list"}):
            with self.subTest(document=doc):
                with open(path, "w", encoding="utf-8") as fh:
                    json.dump(doc, fh)
                self.assertEqual(RUNNER.append_tails(self.env), 0)
                self.assertFalse(os.path.exists(self.journal.path))
                self.assertEqual(self.tails(), [name])

    def test_a_windows_journal_uses_the_checked_platform_read(self):
        platform = mock.Mock()
        refusal = RUNNER.PlatformRefusal("foreign_owner", self.journal.path)
        platform.read_own_file.side_effect = (b"checked journal", refusal)
        with mock.patch.object(RUNNER, "os", types.SimpleNamespace(name="nt")), \
                mock.patch.object(RUNNER, "current_platform", return_value=platform):
            self.assertEqual(RUNNER._read_journal_file(self.journal.path), b"checked journal")
            with self.assertRaises(RUNNER.PlatformRefusal) as failure:
                RUNNER._read_journal_file(self.journal.path)
        self.assertIs(failure.exception, refusal)
        self.assertEqual(platform.read_own_file.call_args_list, [mock.call(self.journal.path)] * 2)

    def test_a_tail_line_over_the_line_limit_is_not_written(self):
        # Review finding 38 of wave 7: the journal's limit of one line holds
        # for the lines of a tail.
        lines = self.lines()
        big = self.journal.render({"event": "delivery", "status": "access-lost", "pad": "x" * (1 << 20)},
                                  line_id="line-big")
        RUNNER.defer_lines(self.journal.path, lines + [big], self.env)
        RUNNER.append_tails(self.env)
        self.assertEqual(self.journal_ids(), ["line-0", "line-1", "line-summary"])

    def test_a_journal_only_and_a_foreground_monitor_append_tails(self):
        # Review finding 39 of wave 7 (P-12: any monitor of the user tries
        # at the start and periodically).
        token = os.path.join(self.root, "skein-mon-live", "token")
        os.mkdir(os.path.dirname(token), 0o700)
        own = RUNNER.Journal(token, "sk-51", env=self.env)
        server = harness.ScriptedServer(lambda h, qs: h.send_json(401, {}))
        self.addCleanup(server.stop)
        executor = RUNNER.Executor()
        self.addCleanup(executor.stop)
        runs = {
            "journal": lambda: RUNNER.work(executor, server.url(), "skm_x", "sk-51", "", token,
                                           sink=RUNNER.JournalSink(own, "journal", None, self.env)),
            "stream": lambda: RUNNER.run_stream_loop(
                executor, server.url(), "skm_x", "sk-51", "", token, {"method": "stream", "preflightId": 1},
                RUNNER.StreamOutput(RUNNER.StreamLimits(None), own, "stream", issue="sk-51"), env=self.env),
        }
        for method, run in sorted(runs.items()):
            with self.subTest(method=method):
                if os.path.exists(self.journal.path):
                    os.remove(self.journal.path)
                RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
                with self.assertRaises(RUNNER.Stop):
                    run()
                self.assertEqual(self.journal_ids(), ["line-0", "line-1", "line-summary"])
                self.assertEqual(self.tails(), [])

    def test_attempt_files_are_swept_without_any_tail(self):
        # Review finding 37 of wave 7: the sweep of attempt files no
        # process holds does not depend on a tail existing.
        led = RUNNER.Ledger(SERVER, "mon-a", ident([addr("orca", "t-1")]), env=self.env, clock=self.clock)
        pending = led.begin([ev("warm")], "c1").attempt
        self.assertIsNotNone(pending)
        pending.release()
        named = os.path.join(self.attempts_dir(), pending.key)
        with open(named, "w"):
            pass  # An owner that died leaves its attempt file unlocked.
        root = RUNNER.ledger_dir(self.env)
        stale = os.path.join(self.attempts_dir(), "0" * 32)
        with open(stale, "w"):
            pass
        self.assertEqual(self.tails(), [])
        real_listdir = os.listdir

        def listdir(path):
            if path == root:
                return [RUNNER.ATTEMPTS_DIR_NAME, RUNNER._server_key(SERVER) + ".json"]
            return real_listdir(path)

        with mock.patch.object(RUNNER.os, "listdir", side_effect=listdir):
            RUNNER.append_tails(self.env)
        self.assertFalse(os.path.exists(stale), "an unheld attempt file was kept")
        self.assertTrue(os.path.exists(named), "the ledger still names this attempt")

    def test_sweeping_keeps_attempt_files_if_a_ledger_cannot_be_read(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        pending = led.begin([ev("warm")], "c1").attempt
        self.assertIsNotNone(pending)
        pending.release()
        named = os.path.join(self.attempts_dir(), pending.key)
        with open(named, "w"):
            pass
        root = RUNNER.ledger_dir(self.env)
        path = os.path.join(root, RUNNER._server_key(SERVER) + ".json")
        for content in ("{", "[]", '{"addressees": [null]}'):
            with self.subTest(content=content):
                with open(path, "w") as saved:
                    saved.write(content)
                RUNNER.append_tails(self.env)
                self.assertTrue(os.path.exists(named), "an unreadable ledger may name the attempt")

        real_listdir = os.listdir

        def listdir(path):
            if path == root:
                raise PermissionError("ledger files cannot be listed")
            return real_listdir(path)

        with mock.patch.object(RUNNER.os, "listdir", side_effect=listdir):
            RUNNER.append_tails(self.env)
        self.assertTrue(os.path.exists(named), "a ledger we cannot list may name the attempt")

    def test_a_ledger_directory_that_takes_nothing_keeps_neither_lines_nor_summary(self):
        state = self.env["XDG_STATE_HOME"]
        os.makedirs(os.path.join(state, RUNNER.USER_DIR_NAME), 0o700)
        with open(RUNNER.ledger_dir(self.env), "w") as fh:
            fh.write("not a directory")
        with self.assertRaises(RUNNER.LedgerUnavailable) as refused:
            RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        self.assertIsInstance(refused.exception.reason, str)
        self.assertTrue(refused.exception.reason)
        self.assertFalse(os.path.exists(self.journal.path))

    def test_the_tail_timer_uses_its_given_interval(self):
        timer = RUNNER.TailTimer(self.env, every=3, clock=self.clock)
        with mock.patch.object(RUNNER, "append_tails") as append:
            timer.maybe()
            self.clock.t += 2
            timer.maybe()
            append.assert_called_once_with(self.env)
            self.clock.t += 1
            timer.maybe()
        self.assertEqual(append.call_args_list, [mock.call(self.env), mock.call(self.env)])

    def test_the_default_tail_interval_blocks_early_retries_after_a_refusal(self):
        timer = RUNNER.TailTimer(self.env, clock=self.clock)
        with mock.patch.object(RUNNER, "append_tails", side_effect=[RUNNER.LedgerUnavailable("refused"), 1]) as append:
            timer.maybe()
            self.clock.t += RUNNER.TAILS_EVERY_SEC - 1
            timer.maybe()
            append.assert_called_once_with(self.env)
            self.clock.t += 1
            timer.maybe()
        self.assertEqual(append.call_args_list, [mock.call(self.env), mock.call(self.env)])

    def test_a_tail_whose_journal_refuses_does_not_stop_another_start(self):
        RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        jdir = os.path.dirname(self.journal.path)
        with open(jdir, "w") as fh:
            fh.write("not a directory")
        RUNNER.ledger_tails_at_start(self.env)  # returns, the start goes on
        self.assertEqual(len(self.tails()), 1)

    def test_a_sweep_counts_valid_tails_after_unreadable_ones(self):
        root = RUNNER.ledger_dir(self.env)
        tails = os.path.join(root, RUNNER.TAILS_DIR_NAME)
        blocked = self.journal.path
        good = [os.path.join(self.root, name, "journal.jsonl") for name in ("first", "second")]
        lines = self.lines(n=1)
        for name, journal in zip(("1-blocked", "2-first", "3-second"), [blocked] + good):
            RUNNER.defer_lines(journal, lines, self.env)
            os.rename(RUNNER._tail_path(root, journal), os.path.join(tails, name))
        with open(os.path.join(tails, "0-unreadable"), "w") as saved:
            saved.write("{")
        with open(os.path.dirname(blocked), "w") as saved:
            saved.write("not a directory")

        self.assertEqual(RUNNER.append_tails(self.env), 2)
        self.assertCountEqual(self.tails(), ["0-unreadable", "1-blocked"])
        for path in good:
            with open(path) as journal:
                self.assertEqual([json.loads(line)["lineId"] for line in journal], ["line-0", "line-summary"])

    def test_appending_a_tail_holds_the_shared_ledger_lock(self):
        RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        lock_path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER.LEDGER_LOCK_NAME)
        append = RUNNER.Journal._append

        def append_while_locked(journal, data):
            with self.assertRaises(RUNNER.LockBusy):
                with RUNNER._FileLock(lock_path, blocking=False):
                    pass
            return append(journal, data)

        with mock.patch.object(RUNNER.Journal, "_append", append_while_locked):
            self.assertEqual(RUNNER.append_tails(self.env), 1)
        self.assertEqual(self.journal_ids(), ["line-0", "line-1", "line-summary"])

    def test_deferring_a_tail_holds_the_lock_and_rechecks_directory_permissions(self):
        lock_path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER.LEDGER_LOCK_NAME)
        write = RUNNER.PosixPlatform.atomic_write

        def change_directory_before_write(path, data, **kwargs):
            with self.assertRaises(RUNNER.LockBusy):
                with RUNNER._FileLock(lock_path, blocking=False):
                    pass
            directory = os.path.dirname(path)
            os.chmod(directory, 0o755)
            try:
                return write(path, data, **kwargs)
            finally:
                os.chmod(directory, 0o700)

        with mock.patch.object(RUNNER.PosixPlatform, "atomic_write", staticmethod(change_directory_before_write)):
            with self.assertRaises(RUNNER.LedgerUnavailable):
                RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        self.assertEqual(self.tails(), [])

    def test_the_start_of_a_monitor_appends_the_tails(self):
        RUNNER.defer_lines(self.journal.path, self.lines(), self.env)
        registry = {"schemaVersion": 1, "general": {"about": "g", "source": "t", "warnings": ["w"]},
                    "agents": [], "channels": [], "shells": {"source": "t", "names": ["sh"]},
                    "zavodEngines": {}}
        import base64
        runner = harness.load_runner(registry=base64.b64encode(json.dumps(registry).encode()).decode())
        reg = runner.load_registry()
        token_dir = os.path.join(self.root, "skein-mon-new")
        os.mkdir(token_dir, 0o700)
        token = os.path.join(token_dir, "token")
        with open(token, "w") as fh:
            fh.write("skm_" + "N" * 43)
        os.chmod(token, 0o600)
        env = dict(self.env, PATH=os.environ.get("PATH", ""), SKEIN_PUBLIC_URL="http://127.0.0.1:9",
                   SKEIN_ISSUE="sk-50", SKEIN_TOKEN_FILE=token, SKEIN_CLIENT="alpha", SKEIN_PLATFORM="posix",
                   SKEIN_MONITOR_CHANNEL="", SKEIN_MONITOR_BLIND="", SKEIN_MONITOR_MODE="run")
        settings = runner.read_settings(env, reg, mode="client")
        line = runner.preflight(token, env, reg, settings, detector=runner.Detector(),
                                placement=runner.place([], reg, settings.record))
        env["SKEIN_MONITOR_PREFLIGHT"] = str(line["preflightId"])
        held = runner.WorkingStart()
        with mock.patch.object(runner, "LOADER_MODE", "client"):
            held.begin(token, env, settings, "sk-50")
        self.addCleanup(held.release)
        self.assertEqual(self.journal_ids(), ["line-0", "line-1", "line-summary"])
        self.assertEqual(self.tails(), [])


class StopClock(object):
    """The clock of a stop by lost access: every sleep moves it on, then
    calls on_sleep with the time slept so far."""

    def __init__(self, on_sleep=None):
        self.slept = 0.0
        self.on_sleep = on_sleep

    def now(self):
        return 1000.0 + self.slept

    def sleep(self, sec):
        self.slept += sec
        if self.on_sleep is not None:
            self.on_sleep(self.slept)


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class BoundedWaitTest(Base):
    """sk-1265, matrix row 30: the steps of a stop by lost access wait for a
    ledger.lock held by another process at most ten seconds."""

    LIMIT = 10

    def steps(self):
        """The ledger and (name, a maker of step(wait=...), the outcome the
        ledger has for event e after it, None for none)."""
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        journal = RUNNER.Journal(os.path.join(self.root, "skein-mon-a", "token"), "sk-1", env=self.env)

        def attempt():
            made = led.begin([ev("e")], "c1").attempt
            made.note_call()
            self.addCleanup(made.release)
            return made
        line = journal.render({"event": "closed", "reason": "token_expired"}, line_id="line-1")
        return led, (
            ("record", lambda: lambda **kw: led.record(["e"], RUNNER.OUTCOME_ACCESS_LOST, **kw),
             RUNNER.OUTCOME_ACCESS_LOST),
            ("defer_lines", lambda: lambda **kw: RUNNER.defer_lines(journal.path, [line], self.env, **kw), None),
            ("abandon", lambda: attempt().abandon, None),
            ("finish", lambda: functools.partial(attempt().finish, QUEUED), QUEUED))

    def each_step(self):
        """Every step on a ledger of its own, made before the lock is taken."""
        for i in range(4):
            Base.setUp(self)
            led, steps = self.steps()
            name, make, outcome = steps[i]
            step = make()
            path = os.path.join(RUNNER._ledger_root(self.env), RUNNER.LEDGER_LOCK_NAME)
            yield name, step, path, lambda led=led: led.outcome_of("e")[0], outcome

    def test_a_lock_held_for_the_whole_limit_refuses_the_step(self):
        for name, step, path, _, _ in self.each_step():
            with self.subTest(step=name):
                foreign = harness.ForeignLock(self, RUNNER.PosixPlatform, path)
                clock = StopClock()
                foreign.take()
                with self.assertRaises(RUNNER.LedgerBusy):
                    step(wait=RUNNER.AccessLoss("token_expired", 401, clock=clock))
                foreign.release()
                self.assertGreater(clock.slept, 0)
                self.assertLessEqual(clock.slept, self.LIMIT + 1e-6)

    def test_a_lock_freed_within_the_limit_is_taken(self):
        for name, step, path, outcome_now, outcome in self.each_step():
            with self.subTest(step=name):
                foreign = harness.ForeignLock(self, RUNNER.PosixPlatform, path)
                clock = StopClock(lambda slept, lock=foreign: slept >= 3 and lock.release())
                foreign.take()
                step(wait=RUNNER.AccessLoss("token_expired", 401, clock=clock))
                self.assertTrue(3 <= clock.slept < self.LIMIT, clock.slept)
                self.assertEqual(outcome_now(), outcome)

    def test_without_a_limit_the_step_waits_as_before(self):
        for name, step, path, outcome_now, outcome in self.each_step():
            with self.subTest(step=name):
                waited = []

                def freed():
                    waited.append(name)
                    foreign.release()
                foreign = harness.ForeignLock(self, RUNNER.PosixPlatform, path, on_blocking=freed)
                foreign.take()
                step()
                self.assertEqual(waited, [name])
                self.assertEqual(outcome_now(), outcome)


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class WindowInFlightTest(Base):
    """Review round 2 of wave 7, row 7 (INV-8 rate window): no attempt of
    an addressee starts while the attempt that holds its window is in
    flight, however long it takes; its end sets the window anew."""

    def test_a_second_monitor_waits_for_the_attempt_in_flight(self):
        who = ident([addr("A", "addr-1")])
        first, second = self.ledger("m1", who), self.ledger("m2", who)
        d1 = first.begin([ev("1")], "c1")
        self.assertIsNotNone(d1.attempt)
        # The first attempt is still in its checks long past its window.
        self.clock.t += 120
        d2 = second.begin([ev("2")], "c1")
        self.assertIsNone(d2.attempt)
        self.assertEqual(d2.pending, ["2"])
        d1.attempt.note_call()
        d1.attempt.finish(QUEUED)
        d1.attempt.release()
        d3 = second.begin([ev("2")], "c1")
        self.assertIsNone(d3.attempt)
        self.assertIsNotNone(d3.wait_until, "the end of the first attempt sets the window anew")
        self.clock.t = d3.wait_until
        d4 = second.begin([ev("2")], "c1")
        self.addCleanup(d4.attempt.release)
        self.assertIsNotNone(d4.attempt)

    def test_a_merge_keeps_every_attempt_in_flight(self):
        # Review round 3 of wave 7, row 22: two live attempts on different
        # events are merged into one addressee; the holder of the window
        # kept by the merge ends refused, and the other one is still in
        # flight: no third attempt starts.
        a = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        b = self.ledger("mon-b", ident([addr("codex", "th-9")]))
        da = a.begin([ev("e1")], "c1")
        self.clock.t += 1
        db = b.begin([ev("e2")], "c2")
        c = self.ledger("mon-c", ident([addr("orca", "t-1"), addr("codex", "th-9")]))
        self.clock.t += 11
        dc = c.begin([ev("e3")], "c1")
        self.assertIsNone(dc.attempt)
        for d in (da, db):
            # The holder of the window the merge kept (the later one) ends
            # refused before send and gives its window back.
            if d is db:
                d.attempt.note_call()
                d.attempt.finish(RUNNER.OUTCOME_REFUSED)
                d.attempt.release()
        self.clock.t += 11
        dc = c.begin([ev("e3")], "c1")
        self.assertIsNone(dc.attempt, "a third attempt started while the first one is in flight")
        da.attempt.release()

    def test_a_merged_window_stays_reserved_after_its_event_has_a_delivered_outcome(self):
        orca = addr("orca", "t-1")
        codex = addr("codex", "th-9")
        first = self.ledger("mon-a", ident([orca]))
        second = self.ledger("mon-b", ident([codex]))
        merged = self.ledger("mon-merged", ident([orca, codex]))
        self.assertEqual(self.deliver(first, ["shared"]).published, ["shared"])
        self.clock.t += 20
        held = second.begin([ev("shared")], "c2").attempt
        self.assertIsNotNone(held)
        self.addCleanup(held.release)

        self.clock.t += 120
        waiting = merged.begin([ev("next")], "c1")
        if waiting.attempt is not None:
            self.addCleanup(waiting.attempt.release)
        self.assertIsNone(waiting.attempt)
        self.assertEqual(waiting.pending, ["next"])
        self.assertEqual(merged.outcome_of("shared")[0], QUEUED)
        with self.assertRaises(RUNNER.AttemptLost):
            held.confirm()
        held.abandon()
        held.release()
        self.assertEqual(self.deliver(merged, ["next"]).published, ["next"])

    def test_a_batch_examines_events_after_pending_closed_and_locally_closed_entries(self):
        ledger = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.assertEqual(self.deliver(ledger, ["closed"]).published, ["closed"])
        self.clock.t += 20
        ledger.record(["local"], "does-not-fit", "c1")
        held = ledger.begin([ev("in-flight")], "c1").attempt
        self.assertIsNotNone(held)
        self.addCleanup(held.release)

        self.clock.t += 120
        batch = [ev(eid) for eid in ("in-flight", "closed", "local", "next")]
        waiting = ledger.begin(batch, "c1")
        if waiting.attempt is not None:
            self.addCleanup(waiting.attempt.release)
        self.assertIsNone(waiting.attempt)
        self.assertEqual(waiting.pending, ["in-flight", "next"])
        self.assertEqual(waiting.closed, {"closed": QUEUED})
        self.assertEqual(waiting.own["local"]["outcome"], "does-not-fit")

    def test_a_retry_of_an_existing_event_does_not_take_a_second_ledger_slot(self):
        ledger = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        with mock.patch.object(RUNNER, "LEDGER_MAX", 1):
            self.assertEqual(self.deliver(ledger, ["retry"], outcome=REFUSED).published, ["retry"])
            retry = ledger.begin([ev("retry")], "c1")
        self.assertIsNotNone(retry.attempt)
        self.addCleanup(retry.attempt.release)
        self.assertEqual(retry.published, ["retry"])

    def test_finishing_a_batch_skips_a_displaced_event_and_records_the_remaining_one(self):
        orca = addr("orca", "t-1")
        codex = addr("codex", "th-9")
        first = self.ledger("mon-a", ident([orca]))
        second = self.ledger("mon-b", ident([codex]))
        merged = self.ledger("mon-merged", ident([orca, codex]))
        self.assertEqual(self.deliver(first, ["shared"], channel="c1").published, ["shared"])
        self.clock.t += 20
        batch = second.begin([ev("shared"), ev("unique")], "c2").attempt
        self.assertIsNotNone(batch)
        self.addCleanup(batch.release)
        batch.note_call()

        self.assertEqual(merged.begin([ev("shared")], "c1").closed, {"shared": QUEUED})
        batch.finish(QUEUED)
        batch.release()
        self.assertEqual(merged.outcome_of("shared")[1]["channel"], "c1")
        outcome, saved = merged.outcome_of("unique")
        self.assertEqual((outcome, saved["channel"]), (QUEUED, "c2"))


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class UnusableLedgerTest(Base):
    """Review round 2 of wave 7, row 21: a ledger document without a usable
    collection of addressees, and a lock directory that vanished, are an
    unusable ledger (no external delivery), not an error of the runner."""

    def test_a_document_without_usable_addressees(self):
        led = self.ledger("m1", ident([addr("A", "addr-1")]))
        self.deliver(led, ["1"])
        path = led._path()
        for name, doc in (("no addressees", {}), ("not a list", {"addressees": {}}),
                          ("an entry that is no object", {"addressees": [1]}),
                          # Review round 3 of wave 7, row 14: an entry the
                          # code would walk into an error.
                          ("an entry without events", {"addressees": [{"processes": [], "addresses": []}]}),
                          ("an event record that is no object", {"addressees": [{"events": {"1": 7}}]}),
                          ("a reservation that is no object",
                           {"addressees": [{"events": {"1": {"delivering": "x"}}}]}),
                          ("addresses that are no list", {"addressees": [{"events": {}, "addresses": {}}]}),
                          ("a window that is no object", {"addressees": [{"events": {}, "window": 5}]}),
                          ("a hold that is no object", {"addressees": [{"events": {}, "holds": {"k": 5}}]})):
            with self.subTest(case=name):
                with open(path) as fh:
                    version = json.load(fh)["version"]
                with open(path, "w") as fh:
                    json.dump(dict(doc, version=version), fh)
                with self.assertRaises(RUNNER.LedgerUnavailable) as refused:
                    led.begin([ev("2")], "c1")
                self.assertEqual(refused.exception.reason, "corrupt")

    def test_damaged_ledger_bytes_are_refused_and_left_untouched(self):
        ledger = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.deliver(ledger, ["first"])
        path = ledger._path()
        for raw in (b"\xff", b"{", b"[]"):
            with self.subTest(raw=raw):
                with open(path, "wb") as handle:
                    handle.write(raw)
                with self.assertRaises(RUNNER.LedgerUnavailable) as refused:
                    ledger.begin([ev("next")], "c1")
                self.assertEqual(refused.exception.reason, "corrupt")
                with open(path, "rb") as saved:
                    self.assertEqual(saved.read(), raw)
                self.assertEqual(self.attempt_files(), [])

    def test_ledger_io_refusals_preserve_the_cause_and_the_saved_outcome(self):
        ledger = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.deliver(ledger, ["first"])
        for method, fallback in (("read_own_file", "read_failed"), ("atomic_write", "write_failed")):
            ownership = RUNNER.PlatformRefusal("foreign_owner", ledger._path())
            for failure, reason in ((ownership, "foreign_owner"),
                                    (OSError(errno.EIO, "fixture I/O refused"), "fixture I/O refused"),
                                    (OSError(), fallback)):
                with self.subTest(method=method, reason=reason):
                    with mock.patch.object(RUNNER.PosixPlatform, method, side_effect=failure):
                        with self.assertRaises(RUNNER.LedgerUnavailable) as refused:
                            ledger.record(["next"], "does-not-fit")
                    self.assertEqual(refused.exception.reason, reason)
                    self.assertEqual(ledger.outcome_of("first")[0], QUEUED)
                    self.assertEqual(ledger.outcome_of("next"), (None, None))

    def test_a_document_with_an_unknown_version_is_left_untouched(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.deliver(led, ["first"])
        path = os.path.join(RUNNER.ledger_dir(self.env), RUNNER._server_key(SERVER) + ".json")
        with open(path) as saved:
            doc = json.load(saved)
        doc["version"] += 1
        with open(path, "w") as saved:
            json.dump(doc, saved)

        with self.assertRaises(RUNNER.LedgerUnavailable) as refused:
            led.begin([ev("next")], "c1")
        self.assertEqual(refused.exception.reason, "corrupt")
        with open(path) as saved:
            self.assertEqual(json.load(saved), doc)
        self.assertEqual(self.attempt_files(), [])

    def test_a_save_rechecks_ledger_permissions_before_replacing_the_document(self):
        led = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        self.deliver(led, ["first"])
        write = RUNNER.PosixPlatform.atomic_write

        def atomic_write(path, data, **kwargs):
            directory = os.path.dirname(path)
            os.chmod(directory, 0o755)
            try:
                return write(path, data, **kwargs)
            finally:
                os.chmod(directory, 0o700)

        with mock.patch.object(RUNNER.PosixPlatform, "atomic_write", staticmethod(atomic_write)):
            with self.assertRaises(RUNNER.LedgerUnavailable):
                led.record(["next"], "does-not-fit")
        self.assertEqual(led.outcome_of("first")[0], QUEUED)
        self.assertEqual(led.outcome_of("next"), (None, None))

    def test_a_lock_whose_directory_vanished(self):
        with self.assertRaises(RUNNER.LedgerUnavailable):
            RUNNER._FileLock(os.path.join(self.root, "gone", "ledger.lock"))


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class WindowHoldTest(Base):
    """sk-1265: an attempt without an event holds the window of its
    addressee; its end puts back the window that was there, or an ordinary
    one of 10 s when the text may have reached the addressee."""

    A, B, C = addr("orca", "a"), addr("orca", "b"), addr("orca", "c")

    def setUp(self):
        Base.setUp(self)
        self.t0 = self.clock.t
        self.a, self.b, self.c = [self.ledger("mon-" + one.value, ident([one])) for one in (self.A, self.B, self.C)]
        self.all = self.ledger("mon-all", ident([self.A, self.B, self.C]))

    def hold(self, ledger, seconds):
        hold = ledger.hold(seconds, "c1").attempt
        self.addCleanup(hold.release)
        return hold

    def end(self, attempt, outcome=REFUSED):
        attempt.finish(outcome)
        attempt.release()

    def merge(self):
        """The three addressees turn out to be one."""
        self.all.record(["merge"], "own-echo")

    def assert_free(self, at=None):
        """The addressee takes an attempt now, or from the time at on."""
        decision = self.all.hold(1, "c1")
        if decision.attempt is not None:
            self.end(decision.attempt)
        self.assertEqual((decision.attempt is None, decision.wait_until), (at is not None, at))

    def assert_in_flight(self):
        decision = self.all.hold(1, "c1")
        self.assertEqual((decision.attempt, decision.wait_until), (None, None))

    def test_a_taken_window_names_its_end_and_an_attempt_in_flight_no_time(self):
        self.deliver(self.a, ["1"])
        self.assert_free(at=self.t0 + 10)
        self.clock.t += 10
        attempt = self.a.begin([ev("2")], "c1").attempt
        self.addCleanup(attempt.release)
        # Its window has run out, the attempt has not ended.
        self.clock.t += 60
        self.assert_in_flight()
        self.end(attempt)
        hold = self.hold(self.a, 5)
        self.clock.t += 60
        self.assert_in_flight()
        self.end(hold)
        self.assert_free()

    def test_a_part_an_older_version_dropped_comes_back_whole(self):
        def parts():
            with open(self.a._path()) as fh:
                (entry,) = json.load(fh)["addressees"]
            return entry.get("holds")
        self.deliver(self.a, ["1"])
        self.clock.t += 10
        hold = self.hold(self.a, 100)
        whole = parts()
        self.assertEqual([(part["monitor"], part["prev"]) for part in whole.values()], [("mon-a", self.t0 + 10)])
        old = harness.load_released_runner()
        old.Ledger(SERVER, "mon-old", old.Identity(None, [old.Address("orca", "a", ())], [], None), env=self.env,
                   clock=self.clock).record(["2"], "own-echo")
        self.assertFalse(parts())
        hold.confirm()
        self.assertEqual(parts(), whole)
        # Its owner dies: the part ends the hold.
        hold.release()
        self.assert_free(at=self.t0 + 20)

    def test_the_end_of_a_hold_puts_back_the_window_a_merge_brought(self):
        for case in ("refused", "withdrawn by an owner that could not write"):
            with self.subTest(case=case):
                Base.setUp(self)
                self.setUp()
                self.deliver(self.a, ["1"])
                self.clock.t += 1
                hold = self.hold(self.b, 100)
                self.merge()
                self.assert_in_flight()
                self.clock.t += 2
                if case == "refused":
                    self.end(hold)
                else:
                    foreign = harness.ForeignLock(self, RUNNER.PosixPlatform, os.path.join(
                        RUNNER.ledger_dir(self.env), RUNNER.LEDGER_LOCK_NAME))
                    foreign.take()
                    with self.assertRaises(RUNNER.LedgerBusy):
                        hold.abandon(RUNNER.AccessLoss("token_expired", 401, clock=StopClock()))
                    foreign.release()
                    hold.release()
                    # The sweep leaves the file that says so.
                    RUNNER.append_tails(self.env)
                    self.assertEqual(self.attempt_files(), [hold.key])
                self.assert_free(at=self.t0 + 10)

    def test_a_dead_owner_leaves_an_ordinary_window(self):
        hold = self.hold(self.a, 100)
        self.clock.t += 3
        hold.release()
        self.assert_free(at=self.t0 + 13)

    def test_a_window_with_an_attempt_gives_back_what_the_holds_left(self):
        # The window of the attempt is the latest; before it stood the
        # longer of two holds.
        def merged():
            self.setUp()
            attempt = self.b.begin([ev("1")], "c1").attempt
            self.addCleanup(attempt.release)
            short, long = self.hold(self.a, 3), self.hold(self.c, 5)
            self.merge()
            return attempt, short, long

        attempt, short, long = merged()
        self.end(long)
        self.end(attempt)
        self.end(short)
        self.assert_free()

        attempt, short, long = merged()
        self.end(short)
        self.end(attempt)
        long.confirm()
        self.end(long)
        self.assert_free()

        attempt, short, long = merged()
        self.end(short, QUEUED)
        self.end(attempt)
        self.end(long)
        self.assert_free(at=self.t0 + 10)

    def test_the_end_of_one_hold_is_the_window_before_the_other(self):
        short, long = self.hold(self.a, 3), self.hold(self.c, 100)
        self.merge()
        self.end(short, QUEUED)
        long.confirm()
        self.end(long)
        self.assert_free(at=self.t0 + 10)

    def test_a_signal_after_the_write_leaves_a_hold_to_its_owner_only(self):
        class Interrupted(list):
            def append(self, attempt):
                list.append(self, attempt)
                raise RUNNER.StopSignal()
        save = self.a._save

        def saved(doc):
            save(doc)
            raise RUNNER.StopSignal()
        owner = []
        with mock.patch.object(self.a, "_save", saved), self.assertRaises(RUNNER.StopSignal):
            self.a.hold(100, "c1", owner=owner)
        self.assertEqual((owner, self.attempt_files()), ([], []))
        self.assert_free()

        owner = Interrupted()
        with self.assertRaises(RUNNER.StopSignal):
            self.a.hold(100, "c1", owner=owner)
        (hold,) = owner
        self.addCleanup(hold.release)
        hold.confirm()
        self.assert_in_flight()
        self.end(hold)
        self.assert_free()

    def test_the_addressee_is_known_by_its_addresses_and_its_process(self):
        def keys(monitor, *args, **kwargs):
            return self.ledger(monitor, ident(*args, **kwargs)).addressee()
        for name, one, two, same in (
                ("one address", keys("m1", [self.A]), keys("m2", [self.A, self.B]), True),
                ("two addresses", keys("m1", [self.A]), keys("m1", [self.B]), False),
                ("one process", keys("m1", [self.A], process=(41, "s")), keys("m2", [self.B], process=(41, "s")), True),
                ("two processes", keys("m1", process=(41, "s")), keys("m1", process=(41, "t")), False),
                ("one monitor", keys("m1"), keys("m1"), True),
                ("two monitors", keys("m1"), keys("m2"), False)):
            with self.subTest(case=name):
                # As they are read back from the state.
                self.assertEqual(any(key in two for key in json.loads(json.dumps(one))), same)


@unittest.skipUnless(os.name == "posix", "the POSIX ledger")
class StillOursTest(Base):
    """K9 of wave 11 round 3 and K2 of wave 13 round 1 (INV-1): after the
    last check of the addressee the reservation is looked at without
    waiting for the ledger's lock. Records merged meanwhile by another
    monitor (the reservation is no longer the attempt's) hand nothing over;
    a lock held right now is a refusal before send, never a wait."""

    def test_a_reservation_taken_during_the_check_hands_nothing_over(self):
        a = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        attempt = a.begin([ev("e1")], "c1").attempt
        self.addCleanup(attempt.release)
        attempt.confirm()
        attempt.still_ours()
        # A third monitor of the same addressee merges the records and the
        # event's reservation becomes another attempt's.
        c = self.ledger("mon-c", ident([addr("orca", "t-1")]))
        c._change(lambda entry: entry["events"]["e1"]["delivering"].update(attempt="another-attempt"))
        with self.assertRaises(RUNNER.AttemptLost):
            attempt.still_ours()

    def test_a_ledger_held_right_now_is_no_proof_of_a_hold(self):
        hold = self.ledger("mon-a", ident([addr("orca", "t-1")])).hold(100, "c1").attempt
        self.addCleanup(hold.release)
        foreign = harness.ForeignLock(self, RUNNER.PosixPlatform, os.path.join(
            RUNNER.ledger_dir(self.env), RUNNER.LEDGER_LOCK_NAME))
        hold.still_ours()
        foreign.take()
        with self.assertRaises(RUNNER.AttemptLost):
            hold.still_ours()
        foreign.release()
        hold.still_ours()

    def test_a_ledger_held_right_now_is_busy_without_a_wait(self):
        # The lock is held by another process that lets go after a few
        # seconds: a look that waited would not hang the test, it would
        # return, and the test fails.
        a = self.ledger("mon-a", ident([addr("orca", "t-1")]))
        attempt = a.begin([ev("e1")], "c1").attempt
        self.addCleanup(attempt.release)
        lock = os.path.join(RUNNER.ledger_dir(self.env), RUNNER.LEDGER_LOCK_NAME)
        holder = subprocess.Popen([sys.executable, "-c",
                                   "import fcntl, os, sys, time\n"
                                   "fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)\n"
                                   "fcntl.flock(fd, fcntl.LOCK_EX)\n"
                                   "print('held', flush=True)\n"
                                   "time.sleep(3)\n", lock], stdout=subprocess.PIPE)
        try:
            self.assertEqual(holder.stdout.readline().strip(), b"held")
            with self.assertRaises(RUNNER.LockBusy):
                attempt.still_ours()
        finally:
            holder.wait()
            holder.stdout.close()


if __name__ == "__main__":
    unittest.main()

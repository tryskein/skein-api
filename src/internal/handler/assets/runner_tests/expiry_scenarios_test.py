#!/usr/bin/env python3
"""The end of the monitor token from the agent's side (sk-1265): matrix rows
98-105 and 117.

Real processes of the starter, the loader and the runner run against
harness.py#MonitorServer, which gives every monitor the events of its own
scope, types and mint. The test plays the agent: it reads what a monitor told
it, mints a new one with the parameters of that very text and starts it. No
event the continuity rule promises may be lost, and every other one lies at
or after the time the agent was told to check from.

The detached monitors deliver through a fake zavod program; their preflight
runs in this process, over a chain of processes whose agent is this one, and
everything after it is a process of its own. The threshold and the deadline
come from the clock of the server, the other times are shortened in the
served body.

Run on its own: python3 internal/handler/assets/runner_tests/expiry_scenarios_test.py
Standard library of Python 3.6 only.
"""

import base64
import hashlib
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import entries_exit_w4_test as w4  # noqa: E402
import harness  # noqa: E402
import preflight_matrix_test as pm  # noqa: E402

ISSUE = "zz-77"
# A type a mint without eventTypes does not deliver.
STATUS = "issue.status_changed"
WARNING = "token_expiring"
EXPIRED = "token_expired"
HIDDEN = "visibility_lost"
# The boundary each message names.
BOUNDARY = {WARNING: "checkSince", EXPIRED: "missedSince", HIDDEN: "missedSince"}
# The clients of the mint, one per method; None: a mint without client.
BOOTSTRAP, STREAM, EXIT, JOURNAL, DETACHED = None, "claude", "kimi", "no-such-agent", "codex"
METHODS = {STREAM: "stream", EXIT: "exit-on-event", JOURNAL: "journal", DETACHED: "detached",
           "gemini": "exit-on-event"}
# A limit of the channel no form of a message but the reference fits.
REFERENCE_LIMIT = 480
GUIDE = os.path.join(HERE, "..", "..", "..", "mcp", "instructions", "full.md")
# How long anything awaited may take.
GUARD_SEC = 90
# A window of the addressee that does not hold the scenarios up.
FAST = {"WINDOW_SEC = 10": "WINDOW_SEC = 1"}


def until(pred, what):
    deadline = time.monotonic() + GUARD_SEC
    while time.monotonic() < deadline:
        value = pred()
        if value:
            return value
        time.sleep(0.05)
    raise AssertionError("not within %d s: %s" % (GUARD_SEC, what))


def together(jobs):
    """Run {name: callable} at the same time; every failure is reported with
    the name of its job."""
    failures = []

    def run(name, job):
        try:
            job()
        except BaseException as exc:  # noqa: BLE001 - reported below
            failures.append((name, exc))

    threads = [threading.Thread(target=run, args=item) for item in jobs.items()]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    if failures:
        raise AssertionError("\n".join("%s: %s: %s" % (n, type(e).__name__, e) for n, e in failures)) \
            from failures[0][1]


def key(event):
    return event["type"], event["entity"]["id"]


def keys(events):
    return set(key(e) for e in events)


class Notice(object):
    """A message as the agent got it: its text and the times it names."""

    def __init__(self, text, times):
        self.text = text
        self.times = times

    @classmethod
    def of_line(cls, line):
        return cls(line["action"], dict((k, line[k]) for k in ("endsAt", "checkSince", "stoppedAt", "missedSince")
                                        if k in line))

    @classmethod
    def of_letter(cls, text):
        return cls(text, dict(re.findall(r" (endsAt|checkSince|stoppedAt|missedSince)=(\S+Z)", text)))

    def mint_args(self, earlier):
        """The parameters of the mint the text asks for. earlier: those of
        the mint of the monitor it is about, which a text that knows only the
        issue tells the agent to repeat."""
        call = re.search(r"skein_get_monitor_script\((.*?)\)", self.text)
        if call is None:
            raise AssertionError("no mint call in %r" % self.text)
        args = dict((name, json.loads(value)) for name, value in
                    re.findall(r'(\w+)=(\[[^\]]*\]|"[^"]*"|true|false)', call.group(1)))
        if "client" not in args:
            for name in ("subtree", "eventTypes"):
                if name not in self.text[call.end():]:
                    raise AssertionError("%s is not named in %r" % (name, self.text))
                args[name] = earlier[name]
        return args


class Scene(object):
    """One server, one user (home, state directory, addressee) and the
    monitors this user started. shorter: {line of the served body: the line
    to serve in its place}; limit: the size of a text the channel takes."""

    def __init__(self, test, legacy=False, limit=None, shorter=None):
        self.test = test
        self.box = pm.Box(test)
        self.runner, self.registry, encoded = pm.RUNNER, pm.REG, None
        if limit is not None:
            with open(harness.REGISTRY_JSON) as fh:
                doc = json.load(fh)
            zavod = [c for c in doc["channels"] if c["id"] == "zavod"][0]
            zavod["limits"]["line"]["max"] = limit
            encoded = base64.b64encode(json.dumps(doc).encode("utf-8")).decode("ascii")
            self.runner = harness.load_runner(registry=encoded)
            self.registry = self.runner.load_registry()
        body = harness.render_runner(poll_sec=1, ceiling_sec=1, registry=encoded)
        for old, new in dict(FAST, **(shorter or {})).items():
            test.assertEqual(body.count("\n%s\n" % old), 1, old)
            body = body.replace("\n%s\n" % old, "\n%s\n" % new)
        self.server = harness.MonitorServer(body.encode("utf-8"), legacy)
        test.addCleanup(self.server.stop)
        self.monitors = []
        self.subtasks = 0
        test.addCleanup(self.kill)

    def monitor(self, args):
        monitor = Monitor(self, args, len(self.monitors) + 1)
        self.monitors.append(monitor)
        return monitor

    def first(self, client):
        """The monitor the agent followed the issue with, started, with one
        event delivered and closed."""
        args = {"id": ISSUE, "subtree": True, "eventTypes": ["comment.created", STATUS]}
        if client is not None:
            args.update({"client": client, "platform": "posix"})
        monitor = self.monitor(args)
        monitor.start()
        monitor.last = self.event()
        monitor.waits_for([monitor.last])
        until(lambda: self.server.since(monitor.token) == (monitor.last["ts"], monitor.last["id"]),
              "a poll from the delivered event")
        return monitor

    def event(self, kind="comment.created", **kw):
        """An event of a subtask of its own."""
        with self.server.lock:
            self.subtasks += 1
            return self.server.emit("%s.%d" % (ISSUE, self.subtasks), kind, **kw)

    def pair(self):
        """What a mint that lost subtree or eventTypes does not deliver: an
        event of a subtask and one of a type outside the default set."""
        return [self.event(), self.event(STATUS)]

    def near_the_end(self):
        """45 minutes are left to the monitors minted at the beginning."""
        self.server.advance(self.server.LIFETIME_SEC - 45 * 60)

    def letters(self):
        return [call["stdin"] for call in self.box.progs["zavod"].calls() if "send" in call["argv"]]

    def kill(self):
        for monitor in self.monitors:
            monitor.kill()


class Monitor(object):
    """A monitor of the agent, minted with args."""

    def __init__(self, scene, args, number):
        self.scene = scene
        self.args = args
        self.client = args.get("client")
        self.token = scene.server.mint(args["id"], args.get("subtree", False), args.get("eventTypes"))
        self.token_file = scene.box.add_token("%s-%d" % (self.client or "bootstrap", number))
        with open(self.token_file, "w") as fh:
            fh.write(self.token)
        self.dir = os.path.dirname(self.token_file)
        starter = os.path.join(self.dir, "starter.py")
        with open(starter, "w") as fh:
            fh.write(harness.starter(client=True))
        os.chmod(starter, 0o600)
        self.starter = starter
        self.digest = hashlib.sha256(scene.server.body).hexdigest()
        self.pre = None
        self.lines = []
        self.last = None
        self.thread = None
        # The agent runs the next cycle after one with the warning.
        self.go_on = threading.Event()
        self.halted = False

    def env(self, **extra):
        values = {"SKEIN_PUBLIC_URL": self.scene.server.url(), "SKEIN_ISSUE": self.args["id"],
                  "SKEIN_RUNNER_SHA256": self.digest,
                  "SKEIN_LOADER_SHA256": hashlib.sha256(harness.served_loader().encode("utf-8")).hexdigest()}
        if self.client is None:
            values.update({"SKEIN_CLIENT": None, "SKEIN_PLATFORM": None, "SKEIN_MONITOR_CHANNEL": None,
                           "SKEIN_MONITOR_BLIND": None})
        else:
            values.update({"SKEIN_PLATFORM": self.args["platform"],
                           "SKEIN_SUBTREE": "1" if self.args.get("subtree") else "",
                           "SKEIN_EVENT_TYPES": ",".join(self.args.get("eventTypes") or [])})
        if self.client == DETACHED:
            values.update(self.scene.box.zavod_env(DETACHED))
        values.update(extra)
        return self.scene.box.env(self.client, self.token_file, **values)

    @property
    def method(self):
        return self.pre["method"] if self.pre else "bootstrap"

    def preflight(self, method):
        if self.client == DETACHED:
            self.pre = self.scene.box.preflight(self.env(), [DETACHED], self.scene.runner, self.scene.registry)
            self.scene.test.assertIsInstance(self.pre, dict, self.pre)
        else:
            proc = subprocess.Popen([sys.executable, self.starter], env=self.env(SKEIN_MONITOR_MODE="preflight"),
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)
            out, err = proc.communicate(timeout=GUARD_SEC)
            self.scene.test.assertEqual(proc.returncode, 0, out + err)
            self.pre = json.loads(out.splitlines()[-1])
        self.scene.test.assertEqual((self.pre["event"], self.pre["method"]), ("preflight", method), self.pre)

    def _spawn(self):
        argv = ["sh", "-c", self.pre["command"]] if self.pre else [sys.executable, "-c", harness.starter(client=False)]
        return subprocess.Popen(argv, env=self.env(), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                universal_newlines=True, start_new_session=True)

    def start(self):
        if self.client is not None and self.pre is None:
            self.preflight(METHODS[self.client])
        if self.method in ("detached", "journal"):
            proc = self._spawn()
            out, _ = proc.communicate(timeout=GUARD_SEC)
            self.scene.test.assertEqual([json.loads(l)["event"] for l in out.splitlines()], ["monitor_started"], out)
        else:
            self.thread = threading.Thread(target=self._follow)
            self.thread.daemon = True
            self.thread.start()

    def _follow(self):
        """Read stdout to its end; of exit-on-event run the next cycle as the
        stop line of this one says."""
        while True:
            cycle = []
            proc = self._spawn()
            for raw in proc.stdout:
                cycle.append(json.loads(raw))
                self.lines.append(cycle[-1])
            proc.stdout.close()
            proc.wait()
            if self.method != "exit-on-event" or not cycle or cycle[-1].get("reason") != "delivered":
                return
            if any(line["event"] == WARNING for line in cycle):
                self.go_on.wait()
            if self.halted:
                return

    def resume(self):
        """A new monitor runs: the agent sees to it that this one does
        too."""
        if self.method == "exit-on-event":
            self.go_on.set()
        elif not self.pids():
            self.start()

    def pids(self):
        """The live processes of this monitor."""
        mark = ("SKEIN_TOKEN_FILE=%s" % self.token_file).encode("utf-8")
        found = []
        for name in os.listdir("/proc"):
            if name.isdigit():
                try:
                    with open("/proc/%s/environ" % name, "rb") as fh:
                        if mark in fh.read().split(b"\0"):
                            found.append(int(name))
                except OSError:
                    pass
        return found

    def _signal(self, signum):
        for pid in self.pids():
            try:
                # Every start leads a session of its own.
                os.killpg(os.getpgid(pid), signum)
            except OSError:
                pass

    def interrupt(self):
        """The tool of the agent ends the process."""
        self._signal(signal.SIGTERM)
        self.gone()

    def gone(self):
        until(lambda: not self.pids(), "the end of the process of %s" % self.token_file)
        if self.thread is not None and self.method != "exit-on-event":
            self.thread.join(GUARD_SEC)

    def kill(self):
        self.halted = True
        self.go_on.set()
        deadline = time.monotonic() + GUARD_SEC
        while (self.pids() or (self.thread is not None and self.thread.is_alive())) and time.monotonic() < deadline:
            self._signal(signal.SIGKILL)
            time.sleep(0.05)

    # --- what the agent sees --------------------------------------------------

    def files(self):
        """The files of the journal, the oldest first."""
        return [self.pre["journal"] + suffix for suffix in (".4", ".3", ".2", ".1", "")]

    def records(self):
        out = []
        for path in self.files():
            try:
                with open(path) as fh:
                    out.extend(json.loads(line) for line in fh if line.endswith("\n"))
            except OSError:
                pass
        return out

    def delivered(self):
        """The events this monitor itself brought to the agent."""
        if self.method in ("detached", "journal"):
            status = "queued" if self.method == "detached" else "journal"
            return set((r["type"], r["issueId"]) for r in self.records()
                       if r["event"] == "delivery" and r["status"] == status)
        return set((l["notification"]["type"], l["notification"]["issue"]) for l in list(self.lines)
                   if l["event"] == "notification")

    def waits_for(self, events):
        until(lambda: keys(events) <= self.delivered(), "%s delivered by %s" % (sorted(keys(events)), self.token_file))

    def last_record(self, sign):
        """The last record of the kind a reference names, in any file of the
        journal, or None."""
        found = [r for r in self.records() if sign in (r["event"], r.get("reason"))]
        return found[-1] if found else None

    def notice(self, sign):
        """The message of this kind, where the method brings it."""
        def look():
            if self.method == "detached":
                heads = (WARNING + " issue=", "reason=%s issue=" % sign)
                found = [text for text in self.scene.letters() if heads[sign != WARNING] in text
                         and " monitor=%s " % os.path.basename(self.pre["journal"]) in text]
                return Notice.of_letter(found[0]) if found else None
            lines = self.records() if self.method == "journal" else list(self.lines)
            found = [line for line in lines if sign in (line["event"], line.get("reason"))]
            return Notice.of_line(found[0]) if found else None
        return until(look, "%s of %s" % (sign, self.token_file))


class ScenarioTest(unittest.TestCase):
    def asks_to_check(self, notice, since):
        """The text sends the agent to the issue from since (None: to the
        whole of it), and to a mint only when no new monitor runs."""
        self.assertRegex(notice.text, r"check .*from %s" % re.escape(since) if since else r"check the whole issue")
        self.assertRegex(notice.text, r"[Ii]f no new monitor runs")

    def polled(self, scene, monitor):
        until(lambda: 200 in scene.server.answers(monitor.token), "the first poll of %s" % monitor.token_file)


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX runner and /proc")
class ReissueTest(ScenarioTest):
    """Row 98: the warning, the new mint by its text, the delivery."""

    def carry(self, client, old_state):
        scene = Scene(self)
        old = scene.first(client)
        cycles = client == EXIT
        scene.near_the_end()
        warning = old.notice(WARNING)
        if old_state == "ended and run again" and not cycles:
            old.interrupt()
        before = scene.pair()
        if old_state == "refused" and not cycles:
            old.waits_for(before)
        new = scene.monitor(warning.mint_args(old.args))
        if old_state == "refused":
            scene.server.revoke(old.token)
            if not cycles:
                old.gone()
        between = scene.pair()
        new.start()
        self.polled(scene, new)
        if old_state != "refused" or cycles:
            old.resume()
        after = scene.pair()
        new.waits_for(between + after)
        if old_state != "refused":
            old.waits_for(before)
        elif cycles:
            # The next cycle of the old one never polled: the boundary names
            # what it left.
            stop = old.notice(EXPIRED)
            for event in before:
                self.assertGreaterEqual(event["ts"], stop.times["missedSince"])
            self.asks_to_check(stop, stop.times["missedSince"])

    def every_state(self, client):
        together(dict((state, lambda state=state: self.carry(client, state))
                      for state in ("running", "ended and run again", "refused")))

    def test_a_mint_without_client(self):
        self.every_state(BOOTSTRAP)

    def test_stream(self):
        self.every_state(STREAM)

    def test_exit_on_event(self):
        self.every_state(EXIT)

    def test_journal(self):
        self.every_state(JOURNAL)

    def test_detached(self):
        self.every_state(DETACHED)


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX runner and /proc")
class BoundaryTest(ScenarioTest):
    """Rows 99 and 100: what the old monitor did not bring lies at or after
    the time the agent was told."""

    def late_mint(self, client):
        scene = Scene(self)
        old = scene.first(client)
        with scene.server.lock:
            scene.server.fail(old.token, 503)
            missed = [scene.event(at=old.last["ts"]), scene.event()]
        new = scene.monitor(old.args)
        new.start()
        self.polled(scene, new)
        scene.server.revoke(old.token)
        stop = old.notice(EXPIRED)
        for event in missed:
            self.assertNotIn(key(event), old.delivered() | new.delivered())
            self.assertGreaterEqual(event["ts"], stop.times["missedSince"])
        self.asks_to_check(stop, stop.times["missedSince"])

    def test_a_late_mint(self):
        together(dict((str(client), lambda client=client: self.late_mint(client))
                      for client in (BOOTSTRAP, STREAM, JOURNAL, DETACHED)))

    def changed_runner(self, named):
        scene = Scene(self)
        scene.server.unnamed_time = not named
        old = scene.first(EXIT)
        with scene.server.lock:
            scene.near_the_end()
            postponed = [scene.event(at=old.last["ts"]), scene.event()]
        warning = old.notice(WARNING)
        with scene.server.lock:
            scene.server.body += b"# a later release\n"
        new = scene.monitor(warning.mint_args(old.args))
        new.start()
        self.polled(scene, new)
        old.resume()
        until(lambda: old.lines[-1].get("reason") == "runner_mismatch", "the end of the old monitor")
        since = warning.times.get("checkSince")
        self.assertEqual(since is not None, named)
        for event in postponed:
            self.assertNotIn(key(event), old.delivered() | new.delivered())
            if named:
                self.assertGreaterEqual(event["ts"], since)
        self.asks_to_check(warning, since)
        self.assertRegex(old.pre["instruction"], r"runner_mismatch.*token_expiring")

    def test_a_changed_runner_after_the_warning(self):
        together({"a named boundary": lambda: self.changed_runner(True),
                  "an unusable position": lambda: self.changed_runner(False)})


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX runner and /proc")
class RejectedCursorTest(ScenarioTest):
    """Row 101: the rest of a page kept by one method, then another method
    and a rejected cursor."""

    def test_the_rest_and_an_event_before_its_position_are_delivered(self):
        scene = Scene(self)
        w4.write_gemini_settings(scene.box.root, w4.GEMINI_SETTINGS)
        monitor = scene.first("gemini")
        # The agent ends with this cycle.
        monitor.halted = True
        with scene.server.lock:
            page = [scene.event(preview="long " * 120) for _ in range(12)]
        monitor.thread.join(GUARD_SEC)
        self.assertFalse(monitor.thread.is_alive())
        rest = [e for e in page if key(e) not in monitor.delivered()]
        self.assertTrue(0 < len(rest) < len(page), len(rest))
        waiting = set(("comment.created", e["entity"]["id"]) for e in rest)
        # From here only the state of the monitor holds the rest.
        scene.server.withdraw(rest)
        early = scene.event(at=scene.server.minted(monitor.token))
        scene.server.reject_cursor(monitor.token)
        shutil.rmtree(os.path.join(scene.box.root, ".gemini"))
        monitor.preflight("journal")
        monitor.start()
        monitor.waits_for([early])
        self.assertIn(400, scene.server.answers(monitor.token))
        kept = set((r["type"], r["issueId"]) for r in monitor.records()
                   if r["event"] == "delivery" and r["status"] == "journal")
        self.assertLessEqual(waiting, kept)


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX runner and /proc")
class LostAccessTest(ScenarioTest):
    """Rows 102 and 104: a detached monitor loses its access."""

    def told_and_replaced(self, reason):
        scene = Scene(self)
        old = scene.first(DETACHED)
        if reason == EXPIRED:
            scene.server.revoke(old.token)
        else:
            scene.server.visible = False
        stop = old.notice(reason)
        old.gone()
        scene.server.visible = True
        new = scene.monitor(stop.mint_args(old.args))
        new.start()
        self.polled(scene, new)
        events = scene.pair()
        new.waits_for(events)
        for event in events:
            self.assertTrue(any(event["entity"]["id"] in text for text in scene.letters()), event)

    def test_the_message_comes_by_the_channel_and_its_mint_delivers(self):
        together(dict((reason, lambda reason=reason: self.told_and_replaced(reason))
                      for reason in (EXPIRED, HIDDEN)))

    def test_the_monitor_ends_when_nothing_takes_its_messages(self):
        scene = Scene(self, shorter={"RETRY_DELAYS_SEC = (5, 30, 120)": "RETRY_DELAYS_SEC = (0.2, 0.2, 0.2)",
                                     "LOST_ACCESS_SEC = 10 * 60": "LOST_ACCESS_SEC = 8"})
        old = scene.first(DETACHED)
        zavod = scene.box.progs["zavod"]
        zavod.respond([{"exit": 12, "stdout": {"zavod": 1, "command": "send", "outcome": "no_connection",
                                               "exit_code": 12, "code": None}}])
        state = os.path.dirname(os.path.dirname(old.pre["journal"]))
        # A file where a directory belongs refuses every user, root too.
        for directory in (os.path.join(state, "journal"), os.path.join(state, "ledger", "tails")):
            shutil.rmtree(directory, ignore_errors=True)
            with open(directory, "w"):
                pass
        accepted = len(zavod.calls())
        scene.event()
        until(lambda: len(zavod.calls()) > accepted, "a refused delivery")
        downloads = scene.server.script_hits
        scene.server.revoke(old.token)
        old.gone()
        self.assertTrue(any("reason=%s " % EXPIRED in text for text in scene.letters()), "no message was tried")
        self.assertFalse(os.path.exists(old.dir))
        scene.runner.take_runner_lock(old.token_file, old.env()).release()
        self.assertEqual(scene.server.answers(old.token).index(401), len(scene.server.answers(old.token)) - 1)
        self.assertEqual(scene.server.script_hits, downloads)


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX runner and /proc")
class ReferenceTest(ScenarioTest):
    """Rows 103 and 117: a channel that takes only the reference."""

    SMALL_JOURNAL = {"JOURNAL_MAX_BYTES = 1 << 20": "JOURNAL_MAX_BYTES = 2000"}

    def test_each_of_two_monitors_leads_to_its_own_record(self):
        scene = Scene(self, limit=REFERENCE_LIMIT, shorter=self.SMALL_JOURNAL)
        monitors = [scene.first(DETACHED), scene.first(DETACHED)]
        names = [os.path.basename(m.pre["journal"]) for m in monitors]
        scene.near_the_end()
        notices = dict(((m, WARNING), m.notice(WARNING)) for m in monitors)
        # The journals turn over between the message and its reading.
        filler = [scene.event() for _ in range(12)]
        for monitor in monitors:
            until(lambda: scene.server.since(monitor.token) == (filler[-1]["ts"], filler[-1]["id"]), "the events")
            self.assertTrue(os.path.exists(monitor.pre["journal"] + ".2"))
        scene.server.revoke(*[m.token for m in monitors])
        for monitor in monitors:
            notices[(monitor, EXPIRED)] = monitor.notice(EXPIRED)
            monitor.gone()
            self.assertFalse(os.path.exists(monitor.dir))
        for text in scene.letters():
            if WARNING in text:
                self.assertEqual(sum(name in text for name in names), 1, text)
        for (monitor, sign), notice in notices.items():
            self.assertNotIn("skein_get_monitor_script", notice.text)
            record = monitor.last_record(sign)
            self.assertIsNotNone(record, (sign, notice.text))
            self.assertEqual(record["monitor"], os.path.basename(monitor.dir))
            full = Notice.of_line(record)
            self.assertEqual(full.times, notice.times)
            self.assertEqual(full.mint_args(monitor.args), monitor.args)
            self.asks_to_check(full, full.times[BOUNDARY[sign]])

    def evicted(self, sign, named):
        scene = Scene(self, limit=REFERENCE_LIMIT, shorter=self.SMALL_JOURNAL)
        scene.server.unnamed_time = not named
        monitor = scene.first(DETACHED)
        position = scene.server.position(monitor.token)[0]
        if sign == WARNING:
            scene.near_the_end()
        elif sign == EXPIRED:
            scene.server.revoke(monitor.token)
        else:
            scene.server.visible = False
        notice = monitor.notice(sign)
        if sign == WARNING:
            # A monitor that runs on turns its journal over by itself.
            for _ in range(32):
                scene.event()
            until(lambda: monitor.last_record(sign) is None, "the eviction of the record")
        else:
            monitor.gone()
            for path in monitor.files():
                if os.path.exists(path):
                    os.remove(path)
        named_rule = re.search(r"None left: (\w+) rule of the Skein guide", notice.text)
        self.assertIsNotNone(named_rule, notice.text)
        self.assertEqual(named_rule.group(1), sign)
        with open(GUIDE, encoding="utf-8") as fh:
            guide = fh.read()
        rule = re.search(r"\n +- `%s`(.*?)(?=\n +- `|\n +These )" % named_rule.group(1), guide, re.S)
        self.assertIsNotNone(rule, "the guide has no rule %s" % sign)
        self.assertIn(BOUNDARY[sign], rule.group(1))
        if named:
            self.assertEqual(notice.times[BOUNDARY[sign]], position)
        else:
            self.assertNotIn(BOUNDARY[sign], notice.times)
            self.assertRegex(guide, r"no time\W+all of it")

    def test_a_reference_without_its_record_leads_to_a_rule_of_the_guide(self):
        together(dict(("%s, %s" % (sign, "named" if named else "no boundary"),
                       lambda sign=sign, named=named: self.evicted(sign, named))
                      for sign in (WARNING, EXPIRED, HIDDEN) for named in (True, False)))


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX runner and /proc")
class EarlierServerTest(ScenarioTest):
    """Row 105: this runner while the server is still, or again, an earlier
    version."""

    def without_token(self, client):
        scene = Scene(self, legacy=True)
        monitor = scene.monitor(dict({"id": ISSUE, "subtree": True, "eventTypes": ["comment.created", STATUS]},
                                     **({"client": client, "platform": "posix"} if client else {})))
        monitor.start()
        self.polled(scene, monitor)
        scene.near_the_end()
        monitor.waits_for(scene.pair())
        monitor.waits_for(scene.pair())
        self.assertFalse([l for l in monitor.lines if l["event"] == WARNING])

    def test_events_come_and_no_warning(self):
        together(dict((str(client), lambda client=client: self.without_token(client))
                      for client in (BOOTSTRAP, STREAM)))

    def changed_server(self, client, to_earlier):
        scene = Scene(self, legacy=not to_earlier)
        if to_earlier:
            monitor = scene.first(client)
        else:
            monitor = scene.monitor(dict({"id": ISSUE, "subtree": True},
                                         **({"client": client, "platform": "posix"} if client else {})))
            monitor.start()
            self.polled(scene, monitor)
            monitor.last = scene.event()
            monitor.waits_for([monitor.last])
        between = []

        def change():
            scene.server.legacy = to_earlier
            between.append(scene.event())

        scene.server.reject_cursor(monitor.token, change)
        reset = until(lambda: [l for l in monitor.lines if l.get("cause") == "cursor_reset"], "the reset line")[0]
        until(lambda: 200 in scene.server.answers(monitor.token)[scene.server.answers(monitor.token).index(400):],
              "a poll without a cursor")
        after = scene.event()
        monitor.waits_for([after])
        self.assertRegex(reset["action"], r"check .*from %s" % re.escape(monitor.last["ts"]))
        if to_earlier:
            self.assertNotIn(key(between[0]), monitor.delivered())
            self.assertGreaterEqual(between[0]["ts"], monitor.last["ts"])
        else:
            monitor.waits_for(between)

    def test_the_text_of_a_reset_is_true_for_either_server(self):
        together(dict(("%s, %s" % (client, "to the earlier" if earlier else "to this one"),
                       lambda client=client, earlier=earlier: self.changed_server(client, earlier))
                      for client in (BOOTSTRAP, STREAM) for earlier in (True, False)))


if __name__ == "__main__":
    unittest.main()

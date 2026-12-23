# --- end of the token: the warning and the lost-access stop -----------------
# The token of a monitor lives at most until its absolute deadline. Shortly
# before it the monitor warns the agent (token_expiring); when access is gone
# it stops with token_expired or visibility_lost. This part holds what both
# messages are made of: the times of the poll answer, the threshold, the
# memory of the warning in the state of the monitor, and the one set of texts
# every output (stdout, journal, channel) takes its form from.
#
# The remaining time is counted by the server's clock only: both ends come
# from one poll answer. How long the warning may still be sent is measured
# from that answer by the monotonic clock. A message carries the issue id,
# the kind or reason, the times, the mint parameters and the name of the
# journal file; nothing of an event ever enters it.

import datetime
import json
import re
import uuid

# The kind of the warning; its line has no "reason": readers know a stop by it.
EXPIRING_EVENT = "token_expiring"
# The stops that mean the access of the token is gone.
LOST_ACCESS_REASONS = ("token_expired", "visibility_lost")
# The warning is due when no more than this is left to the deadline.
EXPIRING_THRESHOLD_SEC = 50 * 60
# The least time between the end of one attempt to warn and the next one.
EXPIRING_RETRY_SEC = 5 * 60
# The forms of a message, the first that fits is sent. A batch program takes
# FORM_BATCH in place of the first two; only a stop line of stdout has
# FORM_MINIMAL.
FORM_FULL = "full"
FORM_SHORT = "short"
FORM_BATCH = "batch"
FORM_REFERENCE = "reference"
FORM_MINIMAL = "minimal"
# What a mint parameter reads when its value cannot be written safely.
SAME_AS_AT_MINT = "the same as at the mint"
# The separator of the parameters in the batch form.
_PARAM_SEPARATOR = " and "

_INSTANT = re.compile(r"\A([0-9]{4})-([0-9]{2})-([0-9]{2})[Tt]([0-9]{2}):([0-9]{2}):([0-9]{2})"
                      r"(?:\.([0-9]+))?(?:([Zz])|([+-])([0-9]{2}):([0-9]{2}))\Z")


# --- times -------------------------------------------------------------------

def parse_instant(value):
    """The UTC datetime of an RFC 3339 moment with a zone, or None for
    anything else (no zone, no such date, not a string). Digits beyond the
    microsecond are dropped."""
    match = _INSTANT.match(value) if isinstance(value, str) else None
    if match is None:
        return None
    year, month, day, hour, minute, second = (int(g) for g in match.groups()[:6])
    micro = int(((match.group(7) or "") + "000000")[:6])
    offset = datetime.timedelta(0)
    if match.group(8) is None:
        off_hours, off_minutes = int(match.group(10)), int(match.group(11))
        if off_hours > 23 or off_minutes > 59:
            return None
        offset = datetime.timedelta(hours=off_hours, minutes=off_minutes)
        if match.group(9) == "-":
            offset = -offset
    try:
        local = datetime.datetime(year, month, day, hour, minute, second, micro, datetime.timezone.utc)
        return local - offset
    except (ValueError, OverflowError):
        return None


def format_instant(moment):
    """A UTC datetime as 2026-01-02T03:04:05Z, the fraction dropped."""
    return "%04d-%02d-%02dT%02d:%02d:%02dZ" % (moment.year, moment.month, moment.day,
                                               moment.hour, moment.minute, moment.second)


def shown_instant(value):
    """How a server time is named to the agent, or None when it is no moment
    with a zone: then it is not named at all."""
    moment = parse_instant(value)
    return None if moment is None else format_instant(moment)


def shown_clock(seconds):
    """How a time of this machine (seconds since the epoch) is named."""
    return format_instant(datetime.datetime.fromtimestamp(seconds, datetime.timezone.utc))


def cursor_boundary(cursor):
    """The boundary of what a monitor at this cursor has not processed, as
    it is named to the agent; None when it is unknown."""
    return shown_instant(cursor.get("ts")) if isinstance(cursor, dict) else None


def token_deadline(answer):
    """(deadline as it is named, seconds left to it by the server's clock)
    of a successful poll answer, or None when its token object is absent or
    unusable. expiresAt and unknown fields do not matter."""
    token = answer.get("token") if isinstance(answer, dict) else None
    if not isinstance(token, dict):
        return None
    deadline = parse_instant(token.get("absoluteDeadline"))
    now = parse_instant(token.get("serverTime"))
    if deadline is None or now is None or now >= deadline:
        return None
    return format_instant(deadline), (deadline - now).total_seconds()


def expiring_deadline(answer):
    """The deadline to warn about when this poll answer is at or past the
    threshold, else None."""
    found = token_deadline(answer)
    if found is None or found[1] > EXPIRING_THRESHOLD_SEC:
        return None
    return found[0]


# --- the memory of the warning -----------------------------------------------

class ExpiryMemory(object):
    """What the state of the monitor remembers about the warning of its
    token (state.py#EXPIRY_STATE_KEY).

    done          the attempts are over: this token gets no more warnings;
    attempt_end   when the last attempt ended (seconds since the epoch), or
                  None;
    unknown       the first delivery with an unknown outcome, or None:
                  {"channel", "addressee" (its address keys), "retried"
                  (its one repeat has begun)}.

    A missing or malformed value and a time of the future read as absent: a
    damaged memory or a clock set back costs a second warning, never the
    only one."""

    def __init__(self, token_file, clock):
        self.token_file = token_file
        self.clock = clock
        now = clock()
        held = load_expiry_state(token_file) or {}
        self._done_at = _past_time(held.get("doneAt"), now)
        self.attempt_end = _past_time(held.get("attemptEndedAt"), now)
        self.unknown = _unknown_outcome(held.get("unknown"))

    @property
    def done(self):
        return self._done_at is not None

    def attempt_allowed(self):
        """Whether an attempt may start now: none ended within the last
        EXPIRING_RETRY_SEC."""
        if self.done:
            return False
        if self.attempt_end is None:
            return True
        since = self.clock() - self.attempt_end
        return since < 0 or since >= EXPIRING_RETRY_SEC

    def mark_done(self):
        """The attempts are over. Raises OSError or PlatformRefusal when the
        state cannot be written; the next save of the state then carries
        it (the same for the other marks)."""
        self._done_at = self.clock()
        self._save()

    def end_attempt(self):
        self.attempt_end = self.clock()
        self._save()

    def note_unknown(self, channel, addressee):
        """The first delivery ended with an unknown outcome; that ends the
        attempt too."""
        self.unknown = {"channel": channel, "addressee": addressee, "retried": False}
        self.end_attempt()

    def begin_retry(self):
        """Its one repeat begins: written before the text is handed over."""
        self.unknown = dict(self.unknown, retried=True)
        self._save()

    def _save(self):
        value = {}
        if self._done_at is not None:
            value["doneAt"] = self._done_at
        if self.attempt_end is not None:
            value["attemptEndedAt"] = self.attempt_end
        if self.unknown is not None:
            value["unknown"] = self.unknown
        save_expiry_state(self.token_file, value)


class ExpiryWatch(object):
    """The observer of one run: every successful poll answer goes through
    note(), the polls nested in a wait included. The threshold is decided by
    such an answer alone, by its serverTime; between answers, and through any
    series of failed polls, the clock of this machine only runs down what the
    last answer left to the deadline (left): a warning is not sent past it.

    announced     this run delivered the warning;
    unrecorded    ... but the state does not hold the mark yet: this run does
                  not repeat the warning, a later one may."""

    def __init__(self, token_file, clock=None, monotonic=None):
        # clock: the wall time as a callable, seconds since the epoch;
        # monotonic: a time that is never set back, clock when that is given
        # alone.
        self.memory = ExpiryMemory(token_file, clock or SystemClock().now)
        self.monotonic = monotonic or clock or SystemClock().monotonic
        self.ends_at = None
        # The deadline of the token by monotonic, None until an answer told
        # it.
        self._end = None
        self.closed = False
        self.announced = False
        self.unrecorded = False
        self._postponed = False
        self._record = None

    def note(self, answer, asked=None):
        """A successful poll answered. asked: when it was sent (monotonic),
        so that a slow answer does not prolong the time left; now without
        it."""
        if answer.get("rootClosed") is True:
            self.closed = True
        found = token_deadline(answer)
        if found is not None:
            self._end = (self.monotonic() if asked is None else asked) + found[1]
        ends_at = expiring_deadline(answer)
        if ends_at is not None:
            self.ends_at = ends_at

    def left(self):
        """Seconds left to the deadline of the token as the last answer that
        named it told; 0 before one."""
        return 0 if self._end is None else max(self._end - self.monotonic(), 0)

    def expected(self, root_closed=False):
        """Whether this token may still get a warning. root_closed: the
        monitor knows of the close of its root from its state."""
        return not (self.memory.done or self.closed or root_closed)

    def due(self, root_closed=False):
        """Whether an attempt to warn starts now."""
        return (self.ends_at is not None and self.left() > 0 and self.expected(root_closed)
                and not self._postponed and self.memory.attempt_allowed())

    @property
    def record(self):
        """The FullRecord of the message, once recorded() was asked."""
        return self._record

    def recorded(self, journal, message):
        """Put the full message into the journal unless a kept file of it
        holds the record this run made; whether the journal holds it."""
        if self._record is None or not self._record.held():
            self._record = FullRecord(journal, message)
        return self._record.keep()

    def delivered(self):
        """The warning reached the delivery point of the method."""
        self.announced = True
        self.conclude()

    def conclude(self):
        """The attempts to warn are over, whatever the last one gave."""
        try:
            self.memory.mark_done()
        except (OSError, PlatformRefusal) as exc:
            self.unrecorded = True
            log_stderr("monitor runner: cannot save that the end of the token was announced (%s); it is "
                       "saved with the next write of the state" % exc)

    def refused(self):
        """Nothing took the warning: the next attempt comes after
        EXPIRING_RETRY_SEC, for this process alone when the state cannot be
        written."""
        try:
            self.memory.end_attempt()
        except (OSError, PlatformRefusal):
            pass

    def unsure_of(self, addressee):
        """The first delivery with an unknown outcome (ExpiryMemory.unknown)
        when it went to this addressee (ledger.py#Ledger.addressee), else
        None: nothing is remembered for another one."""
        unknown = self.memory.unknown
        if unknown is None or not any(key in addressee for key in unknown["addressee"]):
            return None
        return unknown

    def unsure(self, channel, addressee):
        """The first delivery ended with an unknown outcome: its one repeat
        comes after EXPIRING_RETRY_SEC. A state that takes no write leaves
        this to the memory of the process, here and in begin_retry."""
        try:
            self.memory.note_unknown(channel, addressee)
        except (OSError, PlatformRefusal):
            pass

    def begin_retry(self):
        """The repeat begins; written before its text is handed over."""
        try:
            self.memory.begin_retry()
        except (OSError, PlatformRefusal):
            pass

    def postpone(self):
        """The warning is left to the next run, which begins with it: no
        attempt was made."""
        self._postponed = True

    def saved(self):
        """The state was written: a mark that waited went with it
        (state.py#save_expiry_state)."""
        self.unrecorded = False

    def settle(self):
        """Write a mark that waits, if the state takes it now."""
        if not self.unrecorded:
            return
        try:
            self.memory.mark_done()
        except (OSError, PlatformRefusal):
            return
        self.unrecorded = False


def _past_time(value, now):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    # A comparison with NaN is false, so it is refused here too.
    return value if 0 <= value <= now else None


def _unknown_outcome(value):
    if not isinstance(value, dict):
        return None
    channel, addressee, retried = value.get("channel"), value.get("addressee"), value.get("retried")
    if not isinstance(channel, str) or not channel or not isinstance(addressee, list) or not addressee \
            or not isinstance(retried, bool):
        return None
    return {"channel": channel, "addressee": addressee, "retried": retried}


# --- texts -------------------------------------------------------------------
# The short action is made of characters a batch program takes, but for the
# mint call; the batch form is the same action with the tool and its
# parameters named instead of the call.

def _mint_words(issue, env, batch, secrets):
    """How the action names the mint of a new monitor."""
    if batch:
        words = "skein_get_monitor_script and the parameters " + _PARAM_SEPARATOR.join(
            "%s=%s" % (name, _batch_value(value, secrets)) for name, value in mint_params(issue, env))
    else:
        words = mint_call(issue, env)
    if LOADER_MODE != "client":
        # Only the issue id is known here.
        words += ", repeating subtree and eventTypes if the earlier mint set them and adding nothing else,"
    return words


def _batch_value(value, secrets):
    if value is True:
        return "true"
    text = _redact(",".join(value) if isinstance(value, list) else value, secrets)
    if not text or _PARAM_SEPARATOR in text or not BATCH_SAFE_ARG.match(text):
        return SAME_AS_AT_MINT
    return text


def _check_words(issue, boundary):
    """The check of the issue the agent makes itself; issue None: the line
    names it in a field of its own."""
    if boundary is None:
        return "check the whole issue%s yourself, the boundary is unknown" % ("" if issue is None else " " + issue)
    return "check %s yourself from %s inclusive to now" % (
        "the issue" if issue is None else "issue " + issue, boundary)


def cursor_reset_action(issue, cursor, short=False):
    """The action of degraded cursor_reset: the server rejected cursor. True
    for any server that answers the next poll, which carries no cursor.
    short: the same for a tight line, whose field names the issue."""
    check = _check_words(None if short else issue, cursor_boundary(cursor))
    if short:
        return ("Cursor rejected: the monitor reads again from when its token was minted, events since may come "
                "again. A server of an earlier version reads from now, some may not come: %s. Do not restart the "
                "monitor." % check)
    return ("The server rejected this monitor's poll cursor, so the monitor reads again from the moment its "
            "token was minted: events since then may come again. A server of an earlier version reads from "
            "now instead, so some may not come: %s. Do not restart anything; the monitor keeps running." % check)


def cursor_unsaved_text(issue, cursor, cause):
    """The stderr line of a cursor that cannot be saved; cursor is the last
    one the state holds."""
    return ("monitor runner: cannot save the poll cursor (%s); until it is saved, a restart resumes from an "
            "older cursor or from the moment the token was minted: events since then may come again. If the "
            "server is of an earlier version, some may not come after a restart: %s."
            % (cause, _check_words(issue, cursor_boundary(cursor))))


def expiring_action(issue, ends_at, check_since, form=FORM_FULL, preflight=None, env=None, secrets=()):
    """The action of the warning. preflight: the number of the preflight
    result whose working command runs the next cycle of an exit-on-event
    monitor; None for the methods whose process keeps running."""
    full = form == FORM_FULL
    parts = []
    if full:
        parts.append("The token of the monitor for issue %s expires at %s and cannot be renewed: the monitor "
                     "stops then." % (issue, ends_at))
    parts.append("If no new monitor runs yet, mint one with %s and start it." % _mint_words(
        issue, env, form == FORM_BATCH, secrets))
    if preflight is not None:
        parts.append("Only then run the working command of preflight %s again, and after each cycle, until this "
                     "monitor reports its own stop." % preflight)
    else:
        parts.append("Do not stop this monitor, and if its process is ended, run it again the same way, until it "
                     "reports its own stop.")
    if full:
        parts.append("Until then an event may arrive twice.")
    causes = " (runner_mismatch, token_file_missing or token_file_insecure)" if full else ""
    parts.append("If this monitor ends without missedSince and cannot run again%s, do not follow its line: "
                 "keep to one new monitor and %s." % (causes, _check_words(issue, check_since)))
    parts.append("endsAt%s server time." % (" is" if check_since is None else " and checkSince are"))
    return " ".join(parts)


def lost_access_action(reason, issue, missed_since, form=FORM_FULL, journal=None, env=None, secrets=()):
    """The action of a stop by token_expired or visibility_lost: one mint,
    only when no new monitor runs, and the check of the issue from the
    boundary. journal: the name of the journal file, when there is one."""
    full = form == FORM_FULL
    parts = []
    mint = "only if no new monitor runs yet, mint one with %s and start it" % _mint_words(
        issue, env, form == FORM_BATCH, secrets)
    check = "whether or not one already runs, %s" % _check_words(issue, missed_since)
    if reason == "token_expired":
        if full:
            parts.append("The monitor for issue %s has ended: its token expired or was revoked." % issue)
        parts.append("If you stopped this monitor yourself and need not follow the issue any more, do nothing.")
        parts.append("Otherwise, %s, and %s." % (mint, check))
    else:
        if full:
            parts.append("The monitor for issue %s has ended: you no longer have access to its project." % issue)
        parts.append("Do not mint a new monitor until that access is back. If you need not follow the issue any "
                     "more, do nothing.")
        parts.append("Once it is back, %s, and %s." % (mint, check))
    parts.append("Any token_expiring of this monitor is void, read before or after this.")
    if full and missed_since is not None:
        parts.append("Events from missedSince on, that moment included, may not have been delivered.")
    if full and journal:
        parts.append("Earlier events that were not delivered are in the journal file %s." % journal)
    clocks = "stoppedAt is the clock of the agent machine"
    if missed_since is not None:
        clocks += ", missedSince is server time"
    parts.append(clocks + ".")
    return " ".join(parts)


class ExpiryMessage(object):
    """One message, the warning or a lost-access stop, in every form. The
    times and the action are the same in its JSON line and in its channel
    text. Everything it returns is redacted of the monitor's secrets."""

    def __init__(self, issue, journal=None, env=None, secrets=()):
        # journal: the name of the journal file of the monitor, its sign in
        # a channel text; None for a monitor without a journal.
        self.issue = issue
        self.journal = journal
        self.env = env
        self.secrets = [s for s in secrets if s]

    def line(self, form=FORM_FULL):
        """The message as the object of a stdout or journal line."""
        obj = self._head(form)
        obj.update(self._times())
        if form == FORM_REFERENCE:
            obj["action"] = self._line_reference()
        elif form != FORM_MINIMAL:
            obj["action"] = self._action(form)
        return _redact(obj, self.secrets)

    def text(self, form=FORM_FULL, batch=False):
        """The message as the text of a channel; batch: for a batch program,
        whose label has no brackets."""
        label = IDS_ONLY_LABEL if batch else DELIVERY_LABEL + "."
        times = "".join(" %s=%s" % pair for pair in self._times())
        body = self._text_reference() if form == FORM_REFERENCE else self._action(form)
        return _redact("%s %s issue=%s monitor=%s%s. %s" % (
            label, self._sign(), self.issue, self.journal, times, body), self.secrets)

    def _reference(self, record, where, rule):
        return "Do the last %s record of %s or its .1 to .%d. None left: %s." % (
            record, where, JOURNAL_KEEP_FILES - 1, rule)


class ExpiringMessage(ExpiryMessage):
    """The warning: the token ends at ends_at (as token_deadline names it);
    cursor is that of the last closed page."""

    has_minimal = False

    def __init__(self, issue, ends_at, cursor, journal=None, preflight=None, env=None, secrets=()):
        ExpiryMessage.__init__(self, issue, journal, env, secrets)
        self.ends_at = ends_at
        self.check_since = cursor_boundary(cursor)
        self.preflight = preflight

    def _head(self, form):
        return {"event": EXPIRING_EVENT, "issue": self.issue}

    def _sign(self):
        return EXPIRING_EVENT

    def _times(self):
        times = [("endsAt", self.ends_at)]
        if self.check_since is not None:
            times.append(("checkSince", self.check_since))
        return times

    def _action(self, form):
        return expiring_action(self.issue, self.ends_at, self.check_since, form, self.preflight, self.env,
                               self.secrets)

    def _line_reference(self):
        return self._reference(EXPIRING_EVENT, "journal %s" % self.journal,
                               "%s rule of the Skein guide" % EXPIRING_EVENT)

    def _text_reference(self):
        return self._reference(EXPIRING_EVENT, "that journal file", "%s rule of the Skein guide" % EXPIRING_EVENT)


class LostAccessMessage(ExpiryMessage):
    """The stop by reason (LOST_ACCESS_REASONS): stopped_at is the time of
    the refusal by the clock of this machine (seconds since the epoch),
    cursor that of the last closed page, None when it is unknown."""

    has_minimal = True

    def __init__(self, reason, issue, stopped_at, cursor, status=None, journal=None, env=None, secrets=()):
        ExpiryMessage.__init__(self, issue, journal, env, secrets)
        self.reason = reason
        self.status = status
        self.stopped_at = shown_clock(stopped_at)
        self.missed_since = cursor_boundary(cursor)

    def _head(self, form):
        head = {"event": STOPS[self.reason][0], "reason": self.reason}
        if self.status is not None and form != FORM_MINIMAL:
            head["status"] = self.status
        return head

    def _sign(self):
        return "monitor stopped: reason=%s" % self.reason

    def _times(self):
        times = [("stoppedAt", self.stopped_at)]
        if self.missed_since is not None:
            times.append(("missedSince", self.missed_since))
        return times

    def _action(self, form):
        return lost_access_action(self.reason, self.issue, self.missed_since, form, self.journal, self.env,
                                  self.secrets)

    def _line_reference(self):
        # Shorter than the text of a channel: the tightest line limit.
        return "%s: %s is void. Do the last %s record of journal %s or .1 to .%d. None left: that rule of the " \
               "Skein guide." % (self.issue, EXPIRING_EVENT, self.reason, self.journal, JOURNAL_KEEP_FILES - 1)

    def _text_reference(self):
        return "%s of this monitor is void, read before or after. %s" % (
            EXPIRING_EVENT, self._reference(self.reason, "that journal file",
                                            "%s rule of the Skein guide" % self.reason))


def lost_access_message(outcome, issue, token_file=None, env=None, secrets=()):
    """The LostAccessMessage of outcome, a Stop by lost access. A monitor
    with client names its journal file."""
    loss = outcome.loss
    journal = journal_file_name(token_file) if LOADER_MODE == "client" and token_file else None
    return LostAccessMessage(outcome.reason, issue, loss.at, loss.cursor, outcome.status, journal, env, secrets)


# --- the choice of a form ----------------------------------------------------

def choose_line(message, limit=None, unit=UNIT_CHARS, fits=None, record=None):
    """(form, JSON text) of the first form of message that fits in a stdout
    line, or (None, None). fits(text) may constrain the line further (the
    room left in a cycle). record is the FullRecord of the message, without
    which it is not referred to. The minimal form of a stop is the last one
    and is taken whatever the limit: a stop line is always printed."""
    def within(text):
        return (limit is None or measure(text, unit) <= limit) and (fits is None or fits(text))

    for form in (FORM_FULL, FORM_SHORT, FORM_REFERENCE):
        text = _dumps(message.line(form))
        if within(text) and (form != FORM_REFERENCE or _referable(message, record)):
            return form, text
    if message.has_minimal:
        return FORM_MINIMAL, _dumps(message.line(FORM_MINIMAL))
    return None, None


def choose_text(message, limit=None, unit=UNIT_CHARS, batch=False, record=None):
    """(form, text) of the first form of message a channel takes, or
    (None, None). batch: its program is a batch program, whose argument must
    pass BATCH_SAFE_ARG."""
    for form in ((FORM_BATCH,) if batch else (FORM_FULL, FORM_SHORT)) + (FORM_REFERENCE,):
        text = message.text(form, batch)
        if limit is not None and measure(text, unit) > limit:
            continue
        if batch and not BATCH_SAFE_ARG.match(text):
            continue
        if form != FORM_REFERENCE or _referable(message, record):
            return form, text
    return None, None


def _referable(message, record):
    return bool(message.journal) and record is not None and record.keep()


class WrittenRecord(object):
    """A record written as the last step before the choice: held says
    whether the journal took it."""

    def __init__(self, held):
        self.held = held

    def keep(self):
        return self.held


class FullRecord(object):
    """The full line of a message in the journal of its monitor: what a
    reference sends the agent to."""

    def __init__(self, journal, message):
        self.journal = journal
        self.line = message.line(FORM_FULL)
        self.line_id = uuid.uuid4().hex

    def held(self):
        """Whether a kept file of the journal, the current one or a rotated
        one, holds the record."""
        # The current file first: a rotation between the reads moves the
        # record to a file read after it.
        try:
            current = _read_journal_file(self.journal.path)
        except (OSError, PlatformRefusal):
            current = b""
        for raw in (current, _read_rotated(self.journal.path)):
            for line in raw.splitlines():
                try:
                    doc = json.loads(line.decode("utf-8"))
                except ValueError:
                    continue
                if isinstance(doc, dict) and doc.get("lineId") == self.line_id:
                    return True
        return False

    def keep(self):
        """Make sure the journal holds the record, writing it (again) when
        it does not; False when the journal takes no write."""
        if self.held():
            return True
        fields = dict(self.line, lineId=self.line_id)
        event = fields.pop("event")
        try:
            self.journal.lifecycle(event, **fields)
        except (JournalUnavailable, PlatformRefusal, OSError):
            return False
        return True

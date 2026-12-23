# --- stream and exit-on-event with client (US-2, US-3, US-10) -----------------
# The working runner of a stream or exit-on-event result prints on its own
# stdout, which the agent's tool reads. The limits are those of the record's
# method the preflight took (preflight.json "limits"): a line limit, a batch
# limit, a rate (a burst of batches, then one per interval) and a window
# model of the tool.
#
#   - Every line keeps to the line limit, service lines included (monitor_
#     started, degraded, recovered, a stop): too long, it is shortened by
#     text.lifecycle_line ("see journal", then event and reason only). The
#     stop line of a lost access takes the forms of expiry.py instead, the
#     last of them with its times and always printed. An
#     event whose minimal form does not fit is replaced by a stand-in line
#     with its notification id that says to read the journal; when even that
#     does not fit, the event is only in the journal. Both are the outcome
#     "unfit", and the cursor passes the event - once the journal holds it:
#     the journal is its only carrier, so the unfit record is written before
#     the stand-in is printed, and an event whose record cannot be written
#     has no outcome yet. It waits, the cursor does not pass it, and the
#     monitor says degraded journal_unavailable once (recovered when the
#     journal takes a line again). A printed event is delivered by its line;
#     its journal copy failing costs the copy, said by the same degraded.
#   - A batch is one write of whole lines within the batch limit and the
#     window's line limit; service lines count in both. Events that did not
#     go into a batch go into the next one: the cursor of a page is saved
#     only after every event of the page has an outcome.
#   - The rate is a bucket of `burst` batches refilled by one every
#     `intervalSec`; the window budget is a bucket of `budget` windows
#     refilled by one every `refillSec`. A batch waits for both, and for the
#     window of the previous batch to close (its length plus a margin), so
#     two batches never share a window.
#   - stream with client writes every printed event to the journal too.
#   - A page whose events do not all get an outcome in one round keeps the
#     rest (and the cursor after the page, and its rootClosed): the next
#     round takes them from there, not from a new poll whose page may differ
#     (US-12); its poll only keeps the access boundary. exit-on-event keeps
#     the rest in the state for the next cycle.
#   - exit-on-event: a batch, flushed; then the cursor (or, for a page only
#     partly printed, its rest); then exactly one stop line,
#     delivered (paused, exit 0, token kept), whose action names the working
#     command of the preflight result by its number without repeating it.
#     A runner killed between the output and the cursor repeats those events
#     in the next cycle: a repeat, not a loss (US-3). root_closed comes
#     instead of delivered only when the whole last page is out (INV-11).
#   - The warning about the end of the token (expiry.py) is due by any
#     successful poll, those of the access boundary and of a hold included,
#     and goes before the next event; its full text is in the journal first.
#     An exit-on-event cycle that printed it ends with it (delivered, the
#     cursor and the rest as they were) once the state holds its mark; until
#     then the cycle goes on, and its last line gives the same order: the new
#     monitor, then the old working command.
#   - The room of an exit-on-event cycle. Events leave the last line. Until
#     the token has had its warning, service lines leave more: the last line,
#     the reference form of the warning and the shortest event line. Where
#     these do not fit with the full last line, its short view counts beside
#     them (stops.py#ViewedLine), and the full one alone still fits. After
#     the warning the lines leave the view it was printed with; the last
#     line is printed in full whenever the rest of the cycle takes it.

import json
import os
import sys
import time

# The margin after a window closes before the next batch may start.
WINDOW_MARGIN_SEC = 0.1
# A wait shorter than this is none: the refill of a bucket is computed in
# floating point and may stop a hair short of a whole token, a remainder no
# sleep can usefully wait out.
_WAIT_EPSILON_SEC = 1e-6
# Statuses of an event in the journal of a stream or exit-on-event monitor.
STATUS_PRINTED = "printed"
STATUS_UNFIT = "unfit"
# Line limit units of the registry and their measure in text.py.
_LINE_UNITS = {"chars": UNIT_CHARS, "utf16": UNIT_UTF16, "bytes": UNIT_BYTES}
# Batch limit units counted in lines.
_COUNT_UNITS = ("lines", "events")


class StreamLimits(object):
    """The limits of the method the preflight took (registry form, checked
    by the server's validator); every limit is optional."""

    def __init__(self, limits=None):
        limits = limits if isinstance(limits, dict) else {}
        line = limits.get("line") if isinstance(limits.get("line"), dict) else {}
        self.line_max = line.get("max") if line.get("unit") in _LINE_UNITS else None
        self.line_unit = _LINE_UNITS.get(line.get("unit"), UNIT_CHARS)
        batch = limits.get("batch") if isinstance(limits.get("batch"), dict) else {}
        self.batch_max = batch.get("max")
        self.batch_unit = batch.get("unit")
        rate = limits.get("rate") if isinstance(limits.get("rate"), dict) else {}
        self.burst = rate.get("burst")
        self.interval_sec = rate.get("intervalSec")
        window = limits.get("window") if isinstance(limits.get("window"), dict) else {}
        self.window_sec = window["lengthMs"] / 1000.0 if window else None
        self.window_lines = window.get("lines") if window else None
        self.window_budget = window.get("budget") if window else None
        self.window_refill_sec = window.get("refillSec") if window else None

    def lines_cap(self):
        """The most lines one batch may hold, or None."""
        caps = [c for c in (self.window_lines,
                            self.batch_max if self.batch_unit in _COUNT_UNITS else None) if c]
        return min(caps) if caps else None

    def batch_size(self, texts):
        """The size of the lines as one batch in the unit of the batch limit
        (a line and its newline in chars or bytes)."""
        if self.batch_unit in _COUNT_UNITS or self.batch_unit is None:
            return len(texts)
        unit = _LINE_UNITS.get(self.batch_unit, UNIT_CHARS)
        return sum(measure(t, unit) + 1 for t in texts)

    def fits(self, texts):
        cap = self.lines_cap()
        if cap is not None and len(texts) > cap:
            return False
        if self.batch_max and self.batch_unit not in _COUNT_UNITS and self.batch_size(texts) > self.batch_max:
            return False
        return True


class _Bucket(object):
    """capacity tokens, one more every refill_sec, at most capacity."""

    def __init__(self, capacity, refill_sec, now):
        self.capacity = float(capacity)
        self.refill_sec = float(refill_sec)
        self.tokens = float(capacity)
        self.stamp = now

    def wait(self, now):
        """Seconds until a token is there."""
        self.tokens = min(self.capacity, self.tokens + (now - self.stamp) / self.refill_sec)
        self.stamp = now
        return 0.0 if self.tokens >= 1.0 else (1.0 - self.tokens) * self.refill_sec

    def take(self):
        self.tokens = max(self.tokens - 1.0, 0.0)


class BatchWithheld(Exception):
    """The access boundary is not fresh after the pace pause and a poll
    could not renew it: the batch is not written, its events wait."""


class StreamAccessLost(Exception):
    """A poll after the pace pause lost the access: reason is the decision of
    poll_once (token_expired, visibility_lost), status the HTTP status kept
    for diagnostics, loss the AccessLoss of that answer. done: the events
    that got an outcome before it."""

    def __init__(self, reason, status, loss=None):
        Exception.__init__(self, reason)
        self.loss = loss
        self.reason = reason
        self.status = status
        self.done = []


class Pacer(object):
    """When the next batch may be written: a rate token, a window of the
    budget, and the previous window closed. clock and sleep are the
    boundary a test drives with fake time."""

    def __init__(self, limits, clock=None, sleep=None):
        self.clock = clock or time.monotonic
        self.sleep = sleep or time.sleep
        now = self.clock()
        self.buckets = []
        if limits.burst and limits.interval_sec:
            self.buckets.append(_Bucket(limits.burst, limits.interval_sec, now))
        if limits.window_sec:
            self.buckets.append(_Bucket(limits.window_budget, limits.window_refill_sec, now))
        self.window_sec = limits.window_sec
        self.closed_at = None

    def window_open(self):
        """Whether the window of the last batch is still being read: a line
        written now joins it. Without a window model every write is read as
        it comes."""
        if not self.window_sec:
            return True
        return self.closed_at is not None and self.clock() < self.closed_at - WINDOW_MARGIN_SEC

    def wait_turn(self):
        """Wait until a batch may be written and take its turn."""
        while True:
            now = self.clock()
            waits = [b.wait(now) for b in self.buckets]
            if self.closed_at is not None:
                waits.append(self.closed_at - now)
            longest = max(waits) if waits else 0.0
            if longest <= _WAIT_EPSILON_SEC:
                break
            self.sleep(longest)
        for b in self.buckets:
            b.take()
        if self.window_sec:
            # The batch is written now, in one write: its window closes after
            # the window length; the next batch waits a margin more.
            self.closed_at = self.clock() + self.window_sec + WINDOW_MARGIN_SEC


def write_stdout(texts, out=None):
    """Write the lines as one write. The process's stdout gets UTF-8 bytes
    whatever the locale says: the limits count UTF-8, and a locale that
    cannot encode a character must not stop the monitor."""
    data = "".join(t + "\n" for t in texts)
    if out is not None:
        out.write(data)
        out.flush()
        return
    buf = getattr(sys.stdout, "buffer", None)
    if buf is None:
        sys.stdout.write(data)
        sys.stdout.flush()
        return
    sys.stdout.flush()
    buf.write(data.encode("utf-8"))
    buf.flush()


class StreamOutput(object):
    """The stdout of a stream or exit-on-event monitor within its limits."""

    def __init__(self, limits, journal, method, out=None, pacer=None, issue="", secrets=()):
        self.limits = limits
        # The secrets of the monitor (executors.py#monitor_secrets): no
        # line on stdout carries one (INV-6).
        self.secrets = [s for s in secrets if s]
        self.journal = journal
        self.method = method
        self.issue = issue
        self.out = out
        self.pacer = pacer or Pacer(limits)
        # The access boundary asked after the pace pause, right before a
        # batch is written (US-12): True to write, False to withhold the
        # batch; it may raise StreamAccessLost. None: no boundary.
        self.access_check = None
        # A line reserved in the batch just written (the stop line of an
        # exit-on-event cycle): it is written without a turn of its own, when
        # it still fits that batch.
        self.reserved = False
        self.last_batch = []
        # exit-on-event: the tool takes the whole stdout of the cycle as one
        # output, so the batch limit holds for everything this process
        # prints (monitor_started, degraded and recovered included), with
        # room kept all along for the stop line that ends the cycle.
        self.cycle = method == METHOD_EXIT_ON_EVENT
        self.cycle_texts = []
        # Whether the cycle printed events.
        self.cycle_events = False
        self.stop_lines = []
        # The room of the last line, [text]: the one in force, and its views.
        self.room = []
        self._full_room = []
        self._short_room = []
        # What a service line leaves besides it: the reference form of a
        # warning still to come and the shortest event line.
        self._warning_room = []
        self._event_room = []
        self.warned = False
        # When the journal stopped taking lines (the pacer's clock), or None.
        self._journal_failed_at = None

    def keep_room(self, stop_lines, warning=None, event_text=None):
        """exit-on-event: keep room in the cycle for the longest of the stop
        lines that may end it. warning, the reference form of the warning
        about the end of the token (a line object, None when none is to
        come), and event_text, the shortest event line: what service lines
        leave room for too."""
        if not self.cycle:
            return
        self.stop_lines = list(stop_lines)
        self._full_room = self._longest_room(self.stop_lines)
        self._short_room = self._longest_room([_short_view(line) for line in self.stop_lines])
        self.room = self._full_room
        self._warning_room, self._event_room = [], []
        if event_text is not None and self._line_fits(event_text):
            self._event_room = [event_text]
        if warning is not None:
            text = _dumps(_redact(warning, self.secrets))
            if self._line_fits(text):
                self._warning_room = [text]
        self._shorten_room()

    def _shorten_room(self):
        """Keep room for the short view of the last line from now on when the
        full one leaves none to what is still to come, the warning and the
        first event, and the short one does. The full view is printed all
        the same when it fits in the end (_last_line)."""
        if self.warned or self.cycle_events or self.room is not self._full_room:
            return
        rest = self._warning_room + self._event_room
        if not self.fits(self._full_room + rest) and self.fits(self._short_room + rest):
            self.room = self._short_room

    def _longest_room(self, lines):
        longest = self.longest_line(lines)
        return [longest] if longest is not None else []

    def _line_fits(self, text):
        return self.limits.line_max is None or measure(text, self.limits.line_unit) <= self.limits.line_max

    def last_lines(self):
        """exit-on-event: the stop lines that may end the cycle, in the view
        the room is kept for."""
        if self.room is self._full_room:
            return self.stop_lines
        return [_short_view(line) for line in self.stop_lines]

    def _service_rooms(self, obj):
        """The rooms a service line obj of a cycle leaves, each a list of
        lines that must fit after it."""
        event_room = [] if self.cycle_events else self._event_room
        if self.warned:
            return [self.room + event_room]
        # The full view of the last line is kept while it still fits.
        kept = self._full_room if self.fits(self._full_room) else self.room
        if not self._warning_room:
            return [kept]
        rest = self._warning_room + event_room
        if self.fits([short_lifecycle_line(obj, self.limits.line_unit)] + self._full_room + rest):
            return [self._full_room + rest]
        if self.limits.fits(self._short_room + rest):
            return [kept, self._short_room + rest]
        # A limit no warning can get through beside an event: nothing to keep.
        return [kept]

    def fits(self, texts):
        """Whether texts fit as the next lines: one batch, or in
        exit-on-event the rest of the cycle's output."""
        return self.limits.fits(self.cycle_texts + texts if self.cycle else texts)

    def _write(self, texts):
        write_stdout(texts, self.out)
        if self.cycle:
            self.cycle_texts.extend(texts)

    def batch(self, texts, reserve=False, events=True, in_time=None):
        """Write texts as one batch; reserve keeps a line of it for the stop
        line that follows. A batch of events (not a service line) is written
        only once the access boundary holds after the pace pause; one with
        in_time only while that still says so after it."""
        self.pacer.wait_turn()
        if events and self.access_check is not None and not self.access_check():
            raise BatchWithheld()
        if in_time is not None and not in_time():
            raise BatchWithheld()
        self._write(texts)
        self.cycle_events = self.cycle_events or (self.cycle and events)
        self.reserved = reserve
        self.last_batch = list(texts)

    def line(self, obj, fits=None):
        """A service line within the line limit (and fits), or None when not
        even its event and reason fit."""
        return lifecycle_line(_redact(obj, self.secrets), self.limits.line_max, self.limits.line_unit, fits)

    def lifecycle(self, obj, stop=False):
        """A service line: to the journal, and to stdout as a batch of its
        own (or in the reserved place). True when it went to stdout."""
        self._journal_lifecycle(obj)
        return self._print_service(obj, stop)

    def _print_service(self, obj, stop=False):
        if stop:
            text = self._last_line(obj)
        elif self.cycle:
            # Shortened to what the cycle has left beside the rooms it keeps.
            rooms = self._service_rooms(_redact(obj, self.secrets))
            text = self._view(obj, lambda t: all(self.fits([t] + room) for room in rooms))
            if text is None:
                self.reserved = False
        else:
            text = self._view(obj)
        return text is not None and self._print_text(text, stop)

    def _view(self, obj, fits=None):
        """line() of obj, or of its short view when the full one would lose
        its fields."""
        text = self.line(obj, fits)
        short = getattr(obj, "short", None)
        if short is None or text == _dumps(_redact(obj, self.secrets)):
            return text
        return self.line(short, fits)

    def _last_line(self, obj):
        """The text of a stop line: in an exit-on-event cycle the short view
        when the full one does not fit in the rest of the cycle."""
        text = self.line(obj)
        short = getattr(obj, "short", None)
        if self.cycle and short is not None and text is not None and not self.fits([text]):
            return self.line(short)
        return text

    def warning(self, message, record, in_time=None):
        """Print the warning about the end of the token, an ExpiringMessage,
        in the first form that fits; record: whether the journal holds its
        full text (WrittenRecord). In a cycle it leaves the last line and, as
        long as the cycle printed none, an event line: a cycle whose mark is
        not saved goes on to its events. The full view of the last line is
        kept when the reference form fits beside it. in_time: whether it may
        still be printed, asked right before the write. False: no form fits,
        or its time ran out in the pace pause."""
        room = event_room = []
        if self.cycle:
            event_room = [] if self.cycle_events else self._event_room
            reference = _dumps(message.line(FORM_REFERENCE))
            room = self._full_room
            if not self.fits([reference] + room + event_room):
                room = self._short_room
        form, text = choose_line(message, self.limits.line_max, self.limits.line_unit,
                                 fits=lambda t: self.fits([t] + room + event_room), record=record)
        if form is None:
            return False
        try:
            self.batch([text], reserve=self.cycle, events=False, in_time=in_time)
        except BatchWithheld:
            return False
        self.warned = True
        if self.cycle:
            self.room = room
        return True

    def _print_text(self, text, stop):
        if self.cycle and not stop and not self.fits([text] + self.room):
            # The rest of the cycle's output is the room of its stop line:
            # this line is in the journal only.
            self.reserved = False
            return False
        if self.reserved and self._slot_open(text):
            # The line the batch kept room for: no turn of its own.
            self.reserved = False
            self.last_batch.append(text)
            self._write([text])
        else:
            # Not reserved, longer than the room kept, or later than the
            # window of that batch: a batch of its own.
            self.batch([text], events=False)
        if self.cycle and not stop:
            self._shorten_room()
        return True

    def _slot_open(self, text):
        """Whether text may still join the batch just written: it fits, and
        the tool still reads that batch's window (exit-on-event: the cycle
        is read as one output)."""
        if self.cycle:
            return self.fits([text])
        if not self.limits.fits(self.last_batch + [text]):
            return False
        return self.pacer.window_open()

    def longest_line(self, objs):
        """The longest, in the unit of the batch limit, of the service lines
        of objs within the line limit (None for none)."""
        texts = [t for t in (self.line(o) for o in objs or []) if t is not None]
        if not texts:
            return None
        return max(texts, key=lambda t: self.limits.batch_size([t]) if self.limits.batch_unit not in _COUNT_UNITS
                   else measure(t, UNIT_BYTES))

    def event_text(self, n):
        """(text, status) of an event: its line, or the stand-in of an event
        that does not fit (status unfit), or (None, unfit): journal only.
        The line is shortened to the line limit, and further to what a batch
        (exit-on-event: the rest of the cycle) still holds beside the room
        of the stop line, when the batch limit is in characters or bytes."""
        lim = self.limits
        n = _redact(n, self.secrets)
        def fits(text):
            return self.fits([text] + self.room)

        text = notification_line(n, lim.line_max, lim.line_unit, fits=fits)
        if text is not None:
            return text, STATUS_PRINTED
        stub = unfit_stub_line(lim.line_max, lim.line_unit)
        if stub is not None and fits(stub):
            return stub, STATUS_UNFIT
        return None, STATUS_UNFIT

    def take(self, texts, reserve_text=None):
        """How many of texts, from the start, form one batch (with
        reserve_text after them, when given); at least one when the first
        fits alone."""
        tail = [reserve_text] if reserve_text is not None else []
        k = 0
        while k < len(texts) and self.fits(texts[:k + 1] + tail):
            k += 1
        return k

    def record(self, n, status, channel=CHANNEL_STDOUT):
        """The outcome of an event in the journal (on channel, None for an
        outcome no channel took); True when the journal holds it. A journal that cannot be written is said once
        (degraded journal_unavailable); the caller decides what the event
        lost: its outcome (unfit, the journal is its only carrier) or a copy
        (printed)."""
        try:
            self.journal.delivery(n, status, method=self.method, channel=channel)
        except JournalUnavailable as exc:
            self._journal_down(exc)
            return False
        self._journal_up()
        return True

    def _journal_lifecycle(self, obj):
        """The line in the journal; True when the journal holds it."""
        fields = dict(obj)
        event = fields.pop("event", "")
        try:
            self.journal.lifecycle(event, **fields)
        except JournalUnavailable as exc:
            self._journal_down(exc)
            return False
        self._journal_up()
        return True

    def _journal_down(self, exc):
        if self._journal_failed_at is not None:
            return
        self._journal_failed_at = self.pacer.clock()
        log_stderr("monitor runner: the journal cannot be written (%s)" % exc.reason)
        # stdout only: the journal is what failed.
        self._print_service({
            "event": "degraded", "cause": "journal_unavailable", "issue": self.issue,
            "action": "The journal of the monitor for issue %s cannot be written, so notifications that "
                      "only the journal can carry wait (they are not lost) and are delivered once it can "
                      "be written again; the monitor keeps running and retries on its own, so do not "
                      "restart it. If this does not clear, check the journal directory named in the "
                      "preflight line." % self.issue})

    def _journal_up(self):
        if self._journal_failed_at is None:
            return
        failed_for = self.pacer.clock() - self._journal_failed_at
        self._journal_failed_at = None
        self.lifecycle({"event": "recovered", "cause": "journal_unavailable", "issue": self.issue,
                        "failedForSec": int(failed_for)})

    def journal_down(self):
        """Whether the journal is failing (an event may be waiting for it)."""
        return self._journal_failed_at is not None

    def stop_line(self, line, recorded=None):
        """finish() writes the stop line through here. recorded: whether the
        journal holds the line of a lost access, tried already
        (finalize.py#record_stop_line); None: not tried yet."""
        message = getattr(line, "message", None)
        if message is None:
            self.lifecycle(line, stop=True)
            return
        if recorded is None:
            recorded = self._journal_lifecycle(line)
        message.secrets = message.secrets + self.secrets
        _, text = choose_line(message, self.limits.line_max, self.limits.line_unit,
                              fits=lambda t: self.fits([t]), record=WrittenRecord(recorded))
        self._print_text(text, True)


def _short_view(line):
    return getattr(line, "short", None) or line


def print_events(output, events, exit_on_event, stop_lines, statuses=None):
    """Print the events (each with its text from output.event_text) in
    batches. exit_on_event prints one batch, with room for the longest of
    stop_lines (the stop lines that may end the cycle right after it), and
    leaves the rest. Returns the events that got an outcome
    (printed or unfit), in order; statuses, when given, gets the outcome of
    each of them. An unfit event gets its outcome only when
    the journal takes its record, before its stand-in is printed; one the
    journal refuses has none and is neither printed nor returned (it waits
    for the next poll of the same page)."""
    done = []
    pending = []
    for n in events:
        text, status = output.event_text(n)
        if text is None:
            # Only the journal: the outcome is unfit once the journal has
            # it; then the cursor passes it.
            if output.record(n, STATUS_UNFIT):
                done.append(n)
                if statuses is not None:
                    statuses.append(STATUS_UNFIT)
            continue
        pending.append((n, text, status))
    reserve = output.longest_line(stop_lines) if exit_on_event else None
    while pending:
        texts = [t for _, t, _ in pending]
        k = output.take(texts, reserve)
        with_reserve = exit_on_event and k > 0
        if k == 0:
            # Not even one event beside the stop line: the first events go
            # in a batch of their own (each fits alone), the stop line in
            # the next one.
            k = max(output.take(texts), 1)
        chunk, pending = pending[:k], pending[k:]
        # A stand-in points at the journal record of its event: that record
        # first. Dropping lines from a batch keeps it within its limits.
        chunk = [c for c in chunk if c[2] != STATUS_UNFIT or output.record(c[0], STATUS_UNFIT)]
        if not chunk:
            continue
        try:
            output.batch([t for _, t, _ in chunk], reserve=with_reserve)
        except BatchWithheld:
            # The chunk and the rest wait for the next round.
            break
        except StreamAccessLost as exc:
            exc.done = list(done)
            raise
        for n, _, status in chunk:
            if status == STATUS_PRINTED:
                # Delivered by its line; a refused copy is said by degraded.
                output.record(n, status)
            done.append(n)
            if statuses is not None:
                statuses.append(status)
        if exit_on_event:
            break
    return done


def run_stream_loop(executor, base, token, issue, exclusion, token_file, doc, output, env=None):
    """The poll loop of a stream or exit-on-event monitor. Never returns: it
    ends by raising Stop (delivered ends each exit-on-event cycle). exclusion
    is the Exclusion of one's own echo (echo.py): every poll reads it again,
    and the events of its session are not printed. With env it also appends
    the user's deferred tails periodically (P-12)."""
    exclusion = as_exclusion(exclusion)
    exclude_session = exclusion
    tails = TailTimer(env) if env is not None else None
    exit_on_event = doc.get("method") == METHOD_EXIT_ON_EVENT
    cursor = load_cursor(token_file)
    # The close of the root: the sticky flag, the page budget and the
    # summary, kept with the cursor (rootclosed.py).
    root = RootClosed(token_file)
    # The end of the token: every successful poll below goes through it.
    watch = ExpiryWatch(token_file)
    # The stop lines that may follow the batch of an exit-on-event cycle at
    # once: the batch keeps room for the longest.
    keep_cycle_room(output, issue, doc["preflightId"], watch.expected(root.active))

    def warn():
        """Print the warning about the end of the token when it is due."""
        if not watch.due(root.active):
            return
        message = ExpiringMessage(issue, watch.ends_at, cursor, os.path.basename(output.journal.path),
                                  doc["preflightId"] if exit_on_event else None, env, output.secrets)
        if output.warning(message, WrittenRecord(watch.recorded(output.journal, message)),
                          lambda: watch.left() > 0):
            watch.delivered()
        elif watch.left() <= 0:
            # The token ended first: the warning was not given, and nothing
            # is remembered of it.
            pass
        elif output.cycle_events:
            # The events of this cycle took the room: it ends as usual, and
            # the next one begins with the warning.
            watch.postpone()
        else:
            watch.refused()

    def delivered(events):
        """The end of an exit-on-event cycle."""
        number = doc["preflightId"]
        return Stop("delivered", detail={"preflight": number, "events": events} if watch.announced else number)

    def end_warned_cycle():
        # The mark is in the state: the cycle ends with the warning, the
        # events not printed yet are those of the next one.
        if exit_on_event and watch.announced and not watch.unrecorded:
            raise delivered(output.cycle_events)

    def nested_poll():
        """A poll of a hold: the function that takes its successful answer,
        whose events are not delivered."""
        asked = watch.monotonic()

        def answered(payload):
            watch.note(payload, asked)
            warn()
        return answered

    # When the last successful poll answered (the pacer's clock): a batch is
    # written only while it is at most two poll intervals old (US-12).
    fresh = [output.pacer.clock()]

    def access_check():
        if output.pacer.clock() - fresh[0] <= 2 * POLL_INTERVAL_SEC:
            return True
        asked = watch.monotonic()
        status, payload, _, lost = poll_once(executor, base, token, cursor, exclude_session)
        if status == 200 and poll_page_ok(payload):
            fresh[0] = output.pacer.clock()
            watch.note(payload, asked)
            # A warning that is due goes before this batch.
            return not watch.due(root.active)
        if lost is not None:
            raise StreamAccessLost(lost, status, AccessLoss(lost, status, cursor))
        # Any other answer (a 403 without the sign included): the batch is
        # not written and its events wait for the next round.
        return False
    output.access_check = access_check

    def hold(save, *args):
        _save_or_hold(save, token_file, args, output, executor, base, token, cursor, exclude_session, issue,
                      lambda loss: close_on_access_lost(save, args, loss), nested_poll)
        watch.saved()

    def close_on_access_lost(save, args, loss):
        # Lost access while the state cannot be written: every event without
        # an outcome - the unprinted ones being saved and the rest of a page
        # the state already keeps - gets "access lost" without the preview
        # before the stop deletes the token (US-12).
        waiting = list(args[1]) if save is save_remainder else []
        stored = load_remainder(token_file, cursor)
        if stored is not None:
            waiting.extend(n for n in stored[0] if not isinstance(n, dict) or n.get("id") not in seen)
        items, ids = [], set()
        for n in waiting:
            key = n.get("id") if isinstance(n, dict) else None
            if key is None or key in ids:
                continue
            ids.add(key)
            items.append((n, OUTCOME_ACCESS_LOST))
        if items:
            close_stored(output.journal, doc.get("method"), items, loss.reason, env, loss)

    # (events, cursor after the page, rootClosed) of a page received but not
    # yet given an outcome in full; an exit-on-event cycle resumes it from
    # the state.
    # A stream monitor takes such a rest too: a new preflight may have chosen
    # stream after an exit-on-event cycle kept it.
    remainder = load_remainder(token_file, cursor)
    # Ids given an outcome by this process, the most recent SEEN_IDS_CAP of
    # them (a monitor lives up to 12 h).
    seen = set()
    seen_order = []
    backoff = float(POLL_INTERVAL_SEC)
    series_started = None
    series_degraded = False
    while True:
        if tails is not None:
            tails.maybe()
        asked = watch.monotonic()
        status, payload, retry_after, lost = poll_once(executor, base, token, cursor, exclude_session,
                                                       POLL_PAGE_LIMIT)
        # The time of the stop runs from this answer; the boundary is the
        # last closed page.
        loss = None if lost is None else AccessLoss(lost, status, cursor)
        if status == 200 and poll_page_ok(payload):
            if series_degraded:
                output.lifecycle({"event": "recovered", "issue": issue,
                                  "failedForSec": int(time.monotonic() - series_started)})
            series_started = None
            series_degraded = False
            fresh[0] = output.pacer.clock()
            watch.note(payload, asked)
            if remainder is not None:
                # The rest of a page already received: its events, not those
                # of this poll, which only kept the access boundary (US-12).
                source, nxt, root_closed = remainder
            else:
                source = payload.get("notifications") or []
                nxt = payload.get("cursor") if isinstance(payload.get("cursor"), dict) else cursor
                root_closed = payload.get("rootClosed") is True
                root.received(cursor, source, root_closed)
            # Before the events of the page, and without any.
            warn()
            end_warned_cycle()
            events = [n for n in source if not isinstance(n, dict) or n.get("id") not in seen]
            # Events of the excluded session are not printed: their outcome
            # is "own echo" once the journal holds it (US-13); one the journal
            # refuses waits like an unprinted event.
            own = [n for n in events if exclusion.own(n)]
            others = [n for n in events if not exclusion.own(n)]
            statuses = []
            try:
                printed = print_events(output, others, exit_on_event, output.last_lines(), statuses)
            except StreamAccessLost as exc:
                # Lost access wins over the events not printed yet (US-12).
                printed_ids = set(id(n) for n in exc.done)
                close_stored(output.journal, doc.get("method"),
                             [(n, OUTCOME_ACCESS_LOST) for n in events if id(n) not in printed_ids],
                             exc.reason, env, exc.loss)
                raise Stop(exc.reason, status=exc.status, delete_token=True, loss=exc.loss)
            root.tally(statuses)
            # Due by the poll that withheld a batch: before the next one.
            warn()
            if not printed:
                end_warned_cycle()
            done = [n for n in own if output.record(n, OUTCOME_OWN_ECHO, channel=None)] + printed
            for n in done:
                if isinstance(n, dict) and n.get("id") is not None and n.get("id") not in seen:
                    seen.add(n.get("id"))
                    seen_order.append(n.get("id"))
                    if len(seen_order) > SEEN_IDS_CAP:
                        seen.discard(seen_order.pop(0))
            done_ids = set(id(n) for n in done)
            left = [n for n in events if id(n) not in done_ids]
            if not left:
                remainder = None
                if root.page_done(cursor, nxt):
                    # The rest of the page fit and there is nothing more to
                    # read: root_closed wins over delivered (INV-11, US-3).
                    note_read_limited(output.journal, root)
                    raise Stop("root_closed", delete_token=True, detail=root.summary())
                hold(save_cursor, nxt)
                if exit_on_event and others:
                    raise delivered(True)
                cursor = nxt
                # A mark that waited for the state went with the cursor.
                end_warned_cycle()
                # A full page of events already seen: more may follow it, the
                # pause does not grow.
                full = len(payload.get("notifications") or []) >= POLL_PAGE_LIMIT
                backoff = float(POLL_INTERVAL_SEC) if events or full else min(backoff + POLL_INTERVAL_SEC,
                                                                              float(BACKOFF_CEILING_SEC))
                time.sleep(max(jitter(backoff), float(POLL_INTERVAL_SEC)))
                continue
            # Events of the page without an outcome yet: they are kept, the
            # cursor stays before the page, and the next round takes them
            # from here, not from a new poll whose page may differ.
            remainder = (left, nxt, root_closed)
            if exit_on_event and printed:
                # The next cycle takes the rest from the state.
                hold(save_remainder, cursor, left, nxt, root_closed)
                raise delivered(True)
            # Waiting for the journal (stream prints the whole rest of a
            # page): the rest again after a poll interval.
            time.sleep(jitter(float(POLL_INTERVAL_SEC)))
            continue
        if lost is not None:
            if remainder is not None:
                # Lost access wins over the kept rest of a page: its events
                # are not printed, their outcome is "access lost" (US-12).
                close_stored(output.journal, doc.get("method"),
                             [(n, OUTCOME_ACCESS_LOST) for n in remainder[0]], lost, env, loss)
            raise Stop(lost, status=status, delete_token=True, loss=loss)
        # Any other answer, a 403 without the sign included, is a transient
        # failure below: retried without a line of its own.
        if status == 400 and cursor is not None:
            rejected_cursor = cursor
            cursor = None
            if remainder is not None:
                # Received events keep their delivery; after them the reading
                # goes from the mint of the token.
                remainder = (remainder[0], None, remainder[2])
                hold(save_remainder, None, remainder[0], None, remainder[2])
            else:
                hold(save_cursor, None)
            reset, short = ({"event": "degraded", "cause": "cursor_reset", "issue": issue,
                             "action": cursor_reset_action(issue, rejected_cursor, view)} for view in (False, True))
            output.lifecycle(ViewedLine(reset, short))
            time.sleep(jitter(float(POLL_INTERVAL_SEC)))
            continue
        now = time.monotonic()
        if series_started is None:
            series_started = now
        if not series_degraded and now - series_started > STALL_THRESHOLD_SEC:
            series_degraded = True
            output.lifecycle({"event": "degraded", "cause": "poll_failing", "issue": issue,
                              "failingForSec": int(now - series_started), "lastStatus": status,
                              "action": "Polls for issue %s have been failing for a while; the monitor "
                                        "keeps retrying on its own, so do not restart it. If this does not "
                                        "clear, check that the Skein server is reachable." % issue})
        if status == 429:
            wait = retry_after_seconds(retry_after, BACKOFF_CEILING_SEC)
            time.sleep(jitter(min(max(float(wait), float(POLL_INTERVAL_SEC)), float(BACKOFF_CEILING_SEC))))
            continue
        backoff = failure_backoff(backoff)
        time.sleep(jitter(backoff))


def keep_cycle_room(output, issue, preflight, warning_expected):
    """Give an exit-on-event cycle the rooms of its output (StreamOutput
    #keep_room). warning_expected: the token may still get its warning."""
    warning = None
    if warning_expected:
        # Its times are of one length, so any will do.
        moment = shown_clock(0)
        warning = ExpiringMessage(issue, moment, {"ts": moment},
                                  os.path.basename(output.journal.path), preflight).line(FORM_REFERENCE)
    output.keep_room(cycle_stop_lines(issue, preflight), warning, shortest_notification_line(issue))


def cycle_stop_lines(issue, preflight):
    """The stop lines that may end an exit-on-event cycle right after its
    batch, each with its short view when it has one (stops.py#ViewedLine):
    delivered as it is with and without a warning in the cycle, and those of
    a lost access in the minimal form, the one that is always printed (its
    times are of one length)."""
    lines = [cycle_stop_line(reason, issue, preflight)
             for reason in ("delivered", "root_closed", "stopped", "internal_error")]
    lines.append(viewed_line("delivered", issue, {"preflight": preflight, "events": True}, preflight))
    return lines + [LostAccessMessage(reason, issue, 0, {"ts": shown_clock(0)}).line(FORM_MINIMAL)
                    for reason in LOST_ACCESS_REASONS]


def cycle_stop_line(reason, issue, preflight):
    """The stop line finish() prints for reason in a client-mode cycle of
    preflight result `preflight`."""
    detail = {"delivered": preflight, "root_closed": LONGEST_SUMMARY}.get(reason)
    return viewed_line(reason, issue, detail, preflight)


def limited_write(doc, recorded=False):
    """The writer of a stop line that keeps to the line limit of a stream or
    exit-on-event result doc (its start failed before its output existed);
    None for another method or no result: the line is printed as it is.
    recorded: whether the journal holds the line."""
    if not isinstance(doc, dict) or doc.get("method") not in (METHOD_STREAM, METHOD_EXIT_ON_EVENT):
        return None
    limits = StreamLimits(doc.get("limits"))

    def write(line):
        message = getattr(line, "message", None)
        if message is not None:
            _, text = choose_line(message, limits.line_max, limits.line_unit, record=WrittenRecord(recorded))
        else:
            text = lifecycle_line(line, limits.line_max, limits.line_unit)
        if text is not None:
            write_stdout([text])
    return write


def _save_or_hold(save, token_file, args, output, executor, base, token, cursor, exclude_session, issue,
                  on_access_lost=None, on_poll=None):
    """Write the monitor state (the cursor, or the ids printed from a
    partial page). The run goes on only once it is written: the cursor in
    memory moves after its state, and exit-on-event prints delivered only
    for a saved cycle (an unsaved one would print the same events again on
    every run). While the state cannot be written the monitor holds: it says
    degraded state_unavailable once, keeps the access boundary by polling at
    the last saved cursor (401 and a 403 with the visibility-lost sign stop
    it; any other 403 keeps the hold; what such a poll returns is not
    delivered) and tries again every poll interval; recovered
    once it is written. These polls publish no poll_failing line of their
    own: only the two working cycles do. Before a stop by lost access,
    on_access_lost(loss) gives the events without an outcome theirs; loss is
    the AccessLoss of the answer, its boundary the last closed page.
    on_poll() is called before every poll; what it returns gets the answer
    (payload) of a successful one."""
    failed_at = None
    while True:
        try:
            save(token_file, *args)
        except (OSError, PlatformRefusal) as exc:
            if failed_at is None:
                failed_at = time.monotonic()
                log_stderr("monitor runner: cannot save the monitor state (%s)" % exc)
                output.lifecycle({
                    "event": "degraded", "cause": "state_unavailable", "issue": issue,
                    "action": "The monitor for issue %s cannot save its state next to its token file, so it "
                              "holds new notifications (they are not lost) until it can; it keeps running "
                              "and retries on its own, so do not restart it. If this does not clear, check "
                              "that the directory of the token file can be written." % issue})
            time.sleep(jitter(float(POLL_INTERVAL_SEC)))
            answered = on_poll() if on_poll is not None else None
            status, payload, _, lost = poll_once(executor, base, token, cursor, exclude_session)
            if answered is not None and status == 200 and poll_page_ok(payload):
                answered(payload)
            if lost is not None:
                loss = AccessLoss(lost, status, cursor)
                if on_access_lost is not None:
                    on_access_lost(loss)
                raise Stop(lost, status=status, delete_token=True, loss=loss)
            # Any other answer (a 403 without the sign included): the hold
            # goes on.
            continue
        if failed_at is not None:
            output.lifecycle({"event": "recovered", "cause": "state_unavailable", "issue": issue,
                              "failedForSec": int(time.monotonic() - failed_at)})
        return

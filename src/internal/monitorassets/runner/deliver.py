# --- deliver: the delivery pipeline of a detached monitor --------------------
# Every page of the poll is carried to the addressee before the cursor
# passes it (INV-9). For each run of events of a page:
#   attempt (ledger.py, P-11) -> check of the addressee ("Addressee and
#   check", items 3-4) -> the channel's driver -> one outcome by the closed
#   table (classify.py) -> the outcome into the ledger -> the state -> the
#   journal; the cursor moves only when every event of the page has its
#   outcome.
#
# Budget (INV-8): a channel that refuses before send is called again after
# 5, 30 and 120 s — at most 4 calls, all within the idle window of the token
# from the first one; the calls made are kept in the ledger, so a restart
# continues the schedule. Then the event goes to the next non-blind channel
# the preflight found, else the journal (a forced channel has none). The
# switch holds for the current event only: every event starts again with
# the first channel. Each switch on an exhausted budget writes one degraded
# channel_failing with the channel and its last answer; the first delivery
# by that very channel later writes recovered with its name (a delivery by
# another channel does not).
#
# "Unknown" is never repeated and never moves to another channel (INV-2):
# degraded delivery_unknown. "Addressee changed" before the first transfer
# gives the event "unknown" and sends every later event of this process to
# the journal only (degraded addressee_changed). An event whose minimal
# form fits no non-blind channel of the preflight "does not fit": its full
# form goes to the journal and the cursor passes it.
#
# A driver that has a step which may write the text before a final one
# (insert, then Enter) owns the outcome of an attempt it began: before the
# final step it checks the cancel signal and the addressee; a failed check
# withholds the final step and the outcome is "unknown" for the addressee,
# journaled without the preview when access was lost (OST-2-4). The cancel
# signal (access lost, a stop) comes through Cancel.check(); the working
# runner's poll during waits supplies it.
#
# A journal that cannot be written stops new sends and the cursor
# (JournalUnavailable leaves the page undone; the poll goes on). A ledger
# that cannot be used (full, unwritable) - at any step: the attempt, a
# counted call, an outcome, a withdrawal, an outcome without a call - sends
# nothing outside for the rest of the process: degraded state_unavailable
# once, the events go to the journal only, the poll goes on. An outcome a
# call already gave keeps its outcome in the state and the journal.
#
# The warning about the end of the token (expiry.py) goes the same way, by
# the same channels, budget, addressee check and access boundary, before
# whatever the page would send next; the page of an empty poll sends it too.
# A poll inside an event's attempt that shows the threshold before the text
# is handed over withdraws that attempt, uncounted (WarningDue); after it the
# event is carried to its outcome first. The warning is no event: it has no
# record in the ledger and holds the window of the addressee instead
# (ledger.py#WindowHold). How an attempt to warn ends:
#   accepted            marked at once: this token gets no other warning;
#   no call was made    (a busy addressee, the rate window, a stale poll, a
#                       lost hold, ledger.lock held by another monitor) not
#                       an end: it waits, up to the deadline of the token, and
#                       polls;
#   the deadline came   no call begins at or past it, and one under way is
#                       over by then, but for a program the call leaves to
#                       run (detach): it may outlive the deadline by up to
#                       DETACHED_GRACE_SEC; whether access is lost is still
#                       what the server answers;
#   refused, no form    the next channel; after the last one the next attempt
#   fits                comes after EXPIRING_RETRY_SEC;
#   unknown             the channel and the addressee are remembered, and one
#                       repeat goes to that channel after EXPIRING_RETRY_SEC;
#                       its start is written before its text is handed over,
#                       and it is the last whatever it gives;
#   a stop signal       before the hand-over nothing is remembered; after it
#                       the outcome is unknown;
#   addressee changed   only the journal from now on; the monitor that takes
#                       this one over warns the new addressee;
#   delivery is off     the journal holds the full message, no mark.
#
# The message about a stop by lost access goes the same way once more, after
# the stop line (finalize.py), with these differences: nothing is polled and
# no freshness is asked for; one time bounds all of it - waits, repeats,
# channels, each call - LOST_ACCESS_SEC from the answer that lost the access
# (stops.py#AccessLoss); a channel that has no time left to clean up after its
# call passes the rest to the next one; accepted and unknown both end it, and
# so do another addressee and one that is gone. An addressee still busy at the end of that
# time gives "addressee-busy". Its one outcome is a record of the end.

import os
import sys
import time
import traceback

# INV-8: the pauses before the 2nd, 3rd and 4th call of a channel that
# refused before send.
RETRY_DELAYS_SEC = (5, 30, 120)
MAX_CALLS = 1 + len(RETRY_DELAYS_SEC)
# How often the working loop appends deferred journal tails (P-12).
TAILS_EVERY_SEC = 60
# The step of a wait: the cancel signal is checked between steps.
WAIT_STEP_SEC = 1.0
# The answer sign of a call that was not made.
_NOT_SENT = "notSent"
# The outcome of a message about a stop whose turn at the addressee did not
# come in its time.
OUTCOME_BUSY = "addressee-busy"


class DeliveryCancelled(Exception):
    """The cancel signal arrived before the text was handed to a channel:
    reason is what the signal said (token_expired, visibility_lost,
    stopped)."""

    def __init__(self, reason):
        Exception.__init__(self, reason)
        self.reason = reason


class AddresseeChanged(Exception):
    """The addressee is not the one of the preflight (before the first
    transfer)."""


class EchoNow(Exception):
    """An event of the batch became one's own echo after the batch was
    assembled (the exclusion file changed): nothing is handed over, the
    attempt is withdrawn and the events are taken again (US-13)."""


class PollStale(Exception):
    """The last successful poll is older than two intervals: no send until a
    fresh one (US-12); not a refusal of the channel."""


class WarningDue(Exception):
    """A poll before the hand-over of an event showed that the end of the
    token is to be announced: the attempt is withdrawn, the warning goes
    first."""


class NoticeWithdrawn(Exception):
    """A message about the token is not sent any more: the root turned out
    to be closed before the warning was handed over, or a stop signal came
    before that of a stop by lost access."""


class RefusedBeforeSend(Exception):
    """Nothing was handed to the channel: the addressee is not ready (not in
    the foreground, busy), or the call could not be made."""

    def __init__(self, reason):
        Exception.__init__(self, reason)
        self.reason = reason


class NoCancel(object):
    """The cancel signal of a pipeline without a poll: never cancels."""

    def check(self):
        return None

    def known(self):
        return None

    def may_send(self):
        return True


class SystemClock(object):
    def now(self):
        return time.time()

    def monotonic(self):
        return time.monotonic()

    def sleep(self, sec):
        if sec > 0:
            time.sleep(sec)


def identity_from_doc(doc):
    """The Identity of preflight.json's identity document."""
    if not isinstance(doc, dict):
        return None
    process = doc.get("process")
    addresses = [Address(a["channel"], a["value"], tuple(tuple(q) for q in a.get("qualifiers") or []), a.get("env"))
                 for a in doc.get("addresses") or []]
    return Identity(tuple(process) if process else None, addresses, list(doc.get("inherited") or []),
                    doc.get("terminal"))


def _call_seconds(channel, fallback):
    """The own timeout of the channel's call (executor.timeoutSec)."""
    return (channel.get("executor") or {}).get("timeoutSec") or fallback


def _transfer_seconds(channel, fallback):
    """The own timeouts of every call of one transfer: the stage and the
    submit of a blind record besides its insert (blind.py)."""
    stage = (channel.get("stage") or {}).get("timeoutSec") or 0
    submit = ((channel.get("submit") or {}).get("executor") or {}).get("timeoutSec") or 0
    return _call_seconds(channel, fallback) + stage + submit


# The time one check of the addressee may take; an attempt keeps two of
# them besides the wait and the call.
_CHECK_SEC = 10
_CHECKS_SEC = 2 * _CHECK_SEC
# What the transport of a call takes past the call's own timeout (the end of
# a program after its timeout, the close of a request).
_CALL_SLACK_SEC = 2
# What a hold of the addressee's window keeps past the attempt it is for: the
# end of a killed tree of processes and the write of the outcome.
_HOLD_SPARE_SEC = 5


def _reserve_seconds(channel, fallback):
    """The time kept for the call: the own timeouts of every call of one
    transfer and the slack of the transport."""
    return _transfer_seconds(channel, fallback) + _CALL_SLACK_SEC


def _attempt_seconds(channel, fallback):
    """The time of one attempt, one formula for every channel: the idle
    wait's own (0 without an argv wait), the two checks and the time kept
    for the call."""
    return _idle_seconds(channel) + _CHECKS_SEC + _reserve_seconds(channel, fallback)


def _idle_seconds(channel):
    """The own timeout of the channel's idle wait: 0 without an argv wait."""
    idle = channel.get("idle") or {}
    if idle.get("type") != "argv":
        return 0
    return idle.get("timeoutSec") or 0


def _hold_margin(channel):
    """How long a hold outlasts the deadline of its attempt: the unstage
    runs past that deadline."""
    unstage = channel.get("unstage")
    if not unstage:
        return _HOLD_SPARE_SEC
    return (unstage.get("timeoutSec") or PROBE_TIMEOUT_SEC) + _CALL_SLACK_SEC + _HOLD_SPARE_SEC


class Guard(object):
    """The checks of one attempt, within one deadline for all its steps (the
    address check, the idle wait and the call share the attempt's timeout).
    before_send checks the access boundary - no stop answer, the last
    successful poll at most two intervals old (US-12) - then the addressee
    and the idle wait, then the boundary again right before the text is
    handed over, and counts the call in the ledger last; it raises when
    nothing may be handed over. before_commit is asked before the final step
    of a two-step driver: the boundary, then the addressee; False withholds
    the step, and what failed is kept (access lost, addressee changed or
    gone)."""

    def __init__(self, pipeline, channel, attempt, timeout, batch=()):
        self.pipeline = pipeline
        self.channel = channel
        self.attempt = attempt
        # The events of the text, checked against the exclusion in force
        # right before the hand-over.
        self.batch = list(batch)
        self.deadline = pipeline.clock.now() + timeout
        self.total = timeout
        # Set when before_commit failed because access was lost: the
        # journal line goes without the preview.
        self.access_lost = False
        # Set when before_commit found another addressee.
        self.changed = False
        # Set once the text may be handed to the channel (every check held).
        self.handed = False
        # The stop answer before_commit saw: the monitor stops on it once
        # the outcome of the batch is written.
        self.cancel_reason = None
        # Set by a two-step driver once its stage is done: the time kept for
        # the call no longer holds the stage's.
        self.stage_done = False
        # The endpoint file of the channel as this attempt read it, once:
        # its checks and its request go to that end (executors.py
        # #read_endpoint); None until the first check reads it.
        self.endpoint = None

    def remaining(self):
        """The time left of the attempt's deadline; RefusedBeforeSend when
        none is left (nothing is handed over)."""
        left = self.deadline - self.pipeline.clock.now()
        if left <= 0:
            raise RefusedBeforeSend("the time of the call ran out")
        return left

    def boundary(self):
        """The access boundary: DeliveryCancelled for a stop answer,
        PollStale while the last successful poll is too old; what else that
        poll said comes between them."""
        reason = self.pipeline.cancel.check()
        if reason is not None:
            raise DeliveryCancelled(reason)
        self.heed_poll()
        if not self.pipeline.cancel.may_send():
            raise PollStale()

    def heed_poll(self):
        """WarningDue when the end of the token is to be announced first."""
        if self.pipeline.warning_due():
            raise WarningDue()

    def call_timeout(self):
        """The time the call of the channel gets: its own timeout, within
        what is left of the attempt."""
        return min(self.remaining(), _call_seconds(self.channel, self.remaining()))

    def cleanup_timeout(self, own):
        """The time a call that only cleans up may take, its own timeout
        being own: once access is lost, no more than is left to the stop."""
        loss = self.pipeline.access_loss()
        return own if loss is None else min(own, loss.left())

    def reserve(self):
        """The time kept for the call: its own timeouts and the slack of the
        transport (_reserve_seconds), without the stage's once it is done
        (stage_done): its time is spent, not to come."""
        reserve = _reserve_seconds(self.channel, 0)
        if self.stage_done:
            reserve -= (self.channel.get("stage") or {}).get("timeoutSec") or 0
        return reserve

    def check(self):
        """One check of the addressee, within its own time."""
        timeout = min(_CHECK_SEC, self.remaining())
        if ((self.channel.get("executor") or {}).get("http") or {}).get("endpointFile"):
            # The endpoint snapshot of this attempt is kept on the guard.
            self.pipeline.check_addressee(self.channel, timeout, guard=self)
        else:
            self.pipeline.check_addressee(self.channel, timeout)

    def wait_and_keep_the_call(self):
        """The idle wait within its own timeout and never into the time kept
        for the second check and the call; an argv wait with no time left
        is not started (a refusal before send)."""
        idle = _idle_seconds(self.channel)
        room = self.remaining() - self.reserve() - _CHECK_SEC
        if idle and room <= 0:
            raise RefusedBeforeSend("no time is left for the idle wait")
        self.pipeline.wait_idle(self.channel, max(min(room, idle) if idle else room, 0.001))

    def keep_the_call(self):
        """After the last check: the time kept for the call must be left, or
        nothing is sent (a refusal before send, no call)."""
        if self.remaining() < self.reserve():
            raise RefusedBeforeSend("the call would get less than its own time")

    def before_send(self):
        self.prepare()
        self.final()

    def prepare(self):
        """Everything of the transfer that may wait or use the network,
        before the last check of the addressee."""
        self.boundary()
        # Counted first: a refusal of the checks below spends the budget of
        # INV-8 like a refusal of the channel.
        self.count_call()
        self.check()
        self.wait_and_keep_the_call()
        # After the wait: the access boundary, which may poll the server,
        # one's own echo, then the reservation of every event (the ledger's
        # lock and its journal: a merge of the addressee's records may have
        # taken one meanwhile). Everything that may wait comes before the
        # last check of the addressee.
        self.boundary()
        self.check_echo()
        self.attempt.confirm()

    def final(self):
        """The last check of the addressee, then only what is local and
        waits for nothing until the hand-over: one's own echo read again,
        the reservation looked at without waiting for the ledger's lock (a
        lock held now is a refusal before send), the time kept for the
        call, what is already known of access."""
        self.check()
        self.check_echo(save=False)
        try:
            self.attempt.still_ours()
        except LockBusy:
            raise RefusedBeforeSend("the ledger is held by another monitor right now")
        self.keep_the_call()
        self.local_boundary()
        self.handed = True
        self.attempt.handed = True

    def check_echo(self, save=True):
        """Read the exclusion file again (local, no poll): EchoNow when an
        event of the text is now one's own echo. save=False, after the last
        check, only reads: a new value is kept in the state before it."""
        exclusion = getattr(self.pipeline, "exclusion", None)
        read = getattr(exclusion, "current" if save else "peek", None)
        if read is None:
            return
        read()
        if any(exclusion.own(n) for n in self.batch):
            raise EchoNow()

    def local_boundary(self):
        """The access boundary from what is known now, without a poll:
        DeliveryCancelled for a stop answer already received, PollStale
        while the last successful poll is too old."""
        known = getattr(self.pipeline.cancel, "known", None)
        reason = known() if known is not None else None
        if reason is not None:
            raise DeliveryCancelled(reason)
        if not self.pipeline.cancel.may_send():
            raise PollStale()

    def count_call(self):
        self.attempt.note_call()

    def before_commit(self):
        # The boundary that may poll the server first, then the addressee,
        # so no network wait comes between the addressee check and Enter.
        if not self._commit_boundary(self.pipeline.cancel.check):
            return False
        try:
            self.check()
        except AddresseeChanged:
            self.changed = True
            return False
        except RefusedBeforeSend:
            return False
        # Last, right before the final step and without the network: a stop
        # answer already received or a poll grown stale withholds it.
        return self._commit_boundary(getattr(self.pipeline.cancel, "known", None))

    def _commit_boundary(self, ask):
        reason = ask() if ask is not None else None
        if reason is not None:
            self.access_lost = True
            self.cancel_reason = reason
            return False
        return bool(self.pipeline.cancel.may_send())


class _NoticeGuard(Guard):
    """The guard of a message about the token: the checks of an event's
    attempt over the hold of the window, without an echo, no later than the
    message may be sent at all (_Warning, _StopNotice)."""

    def __init__(self, pipeline, channel, hold, timeout, notice):
        Guard.__init__(self, pipeline, channel, hold, timeout)
        self.notice = notice
        end = notice.end(channel)
        # The time of the message, not that of the attempt, ends the call.
        self.cut = end < self.deadline
        self.deadline = min(self.deadline, end)
        # The hold must outlast the calls still to come: whole, or up to the
        # time of the message when that cuts them short.
        hold.need = lambda: self._time_to_come() + _hold_margin(channel)

    def remaining(self):
        """... and no more than is left to the message, whose time a step of
        the machine's clock does not move."""
        left = min(Guard.remaining(self), self.notice.left(self.channel))
        if left <= 0:
            raise RefusedBeforeSend("the time of the message ran out")
        return left

    def keep_the_call(self):
        # A call the time of the message would cut short still goes: it is
        # interrupted then. Not one with a stage: no time would be left to
        # take the staged text back.
        if self.cut and not self.channel.get("stage"):
            self.remaining()
        else:
            Guard.keep_the_call(self)

    def _time_to_come(self):
        if self.cut:
            left = min(self.deadline - self.pipeline.clock.now(), self.notice.left(self.channel))
            return min(self.reserve(), max(left, 0))
        return self.reserve()

    def check_echo(self, save=True):
        pass

    def prepare(self):
        # Less than one call from the start: a refusal, not a hold to wait
        # for.
        self.keep_the_call()
        Guard.prepare(self)


class _WarningGuard(_NoticeGuard):
    """... of the warning about the end of the token."""

    def heed_poll(self):
        if self.pipeline.watch.closed:
            raise NoticeWithdrawn()

    def _commit_boundary(self, ask):
        # The poll of ask may be the one that tells of the close.
        return Guard._commit_boundary(self, ask) and not self.pipeline.watch.closed

    def prepare(self):
        _NoticeGuard.prepare(self)
        if self.notice.retry:
            self.pipeline.watch.begin_retry()


class _StopGuard(_NoticeGuard):
    """... of the message about a stop by lost access: the server is asked
    nothing, and a stop signal withholds every step not begun yet."""

    def boundary(self):
        self.local_boundary()

    def local_boundary(self):
        if stop_signalled():
            raise NoticeWithdrawn()

    def _commit_boundary(self, ask):
        return not stop_signalled()

    def cleanup_timeout(self, own):
        return min(own, self.notice.loss.left())


class _BriefWait(object):
    """The waits for ledger.lock of one attempt to warn, all of them within
    WAIT_STEP_SEC: a lock held longer is waited for between attempts, where
    the monitor polls."""

    def __init__(self, clock):
        self.clock = clock
        self.left = WAIT_STEP_SEC

    def wait_for_lock(self):
        step = min(LOCK_WAIT_STEP_SEC, self.left)
        if step <= _NO_WAIT_SEC:
            return False
        self.clock.sleep(step)
        self.left -= step
        return True


class _Warning(object):
    """The warning about the end of the token as the delivery of a message
    sees it (DeliverySink._notice_by). retry: this is the one repeat after
    an unknown outcome."""

    guard = _WarningGuard

    def __init__(self, sink, message, retry):
        self.sink = sink
        self.message = message
        self.retry = retry

    @property
    def record(self):
        return self.sink.watch.record

    @property
    def lock_wait(self):
        """The bound of the waits for ledger.lock before the hand-over, a
        new one for every attempt."""
        return _BriefWait(self.sink.clock)

    def left(self, channel):
        """Seconds left to a call of the channel."""
        return self.sink.watch.left() - _end_seconds(channel)

    def end(self, channel):
        """The time by which a call of the channel must be over."""
        return self.sink.clock.now() + self.left(channel)

    def ended(self):
        """Whether no channel is to be called any more."""
        return self.sink.watch.closed or self.sink.watch.left() <= 0

    def over(self, channel):
        """Whether this channel is not to be called any more."""
        return self.ended() or self.left(channel) <= 0

    def wait(self, channel, until):
        """Sleep until the time until, polling; no longer than the channel may
        still be called, which a clock set back does not prolong."""
        clock = self.sink.clock
        while not self.over(channel) and clock.now() < until:
            reason = self.sink.cancel.check()
            if reason is not None:
                raise DeliveryCancelled(reason)
            if self.over(channel):
                return
            clock.sleep(min(WAIT_STEP_SEC, max(until - clock.now(), 0), self.left(channel)))

    def end_wait(self):
        """The bound of the wait for ledger.lock at the end of an attempt. A
        hold not ended in it is one of a dead owner to whoever looks next
        (ledger.py#_settle_holds)."""
        loss = self.sink.access_loss()
        return _BriefWait(self.sink.clock) if loss is None else loss

    def note(self, outcome, channel_id, changed=False):
        """The memory of the outcome, before anything else is written: a
        process that dies after it does not send the warning again."""
        watch = self.sink.watch
        if outcome in DELIVERED_OUTCOMES:
            watch.delivered()
        elif self.retry:
            # A repeat that met another addressee marks nothing: the begun
            # repeat is over for the old one, the new one is still to be
            # warned.
            if not changed:
                watch.conclude()
        elif outcome == OUTCOME_UNKNOWN:
            watch.unsure(channel_id, self.sink.ledger.addressee())

    def said(self, status, channel_id, sign):
        """What the channel gave, beside the full message in the journal."""
        self.sink.lifecycle(_notice_outcome(EXPIRING_EVENT, self.sink.issue, status, channel_id, sign))

    def addressee_changed(self):
        self.sink._addressee_changed()

    def unsent(self, channel_id, waiting, sign):
        """The time to send ended between two calls: the refusal known by
        then is what the channel gave."""
        if sign is not None:
            self.said(OUTCOME_REFUSED, channel_id, sign)


class _StopNotice(object):
    """The message about a stop by lost access, as _Warning. outcome is the
    line of what became of it: the last thing said."""

    guard = _StopGuard
    retry = False

    def __init__(self, sink, message, record, loss):
        self.sink = sink
        self.message = message
        self.record = record
        self.loss = loss
        self.lock_wait = loss.lock_wait()
        self.outcome = None

    def left(self, channel):
        return self.loss.left() - _end_seconds(channel)

    def end(self, channel):
        return self.sink.clock.now() + self.left(channel)

    def ended(self):
        return stop_signalled() or self.loss.left() <= 0

    def over(self, channel):
        return self.ended() or self.left(channel) <= 0

    def wait(self, channel, until):
        until = min(until, self.end(channel))
        while not self.over(channel) and self.sink.clock.now() < until:
            self.sink.clock.sleep(min(WAIT_STEP_SEC, until - self.sink.clock.now()))

    def end_wait(self):
        return self.loss.lock_wait(LOST_ACCESS_LOCK_SEC)

    def note(self, outcome, channel_id, changed=False):
        pass

    def said(self, status, channel_id, sign):
        self.outcome = _notice_outcome(self.message.reason, self.sink.issue, status, channel_id, sign)

    def addressee_changed(self):
        pass

    def unsent(self, channel_id, waiting, sign):
        if waiting and not stop_signalled():
            self.said(OUTCOME_BUSY, channel_id, None)
        elif waiting or sign is not None or self.outcome is None:
            self.said(OUTCOME_REFUSED, channel_id, sign or {
                _NOT_SENT: "a stop signal came" if stop_signalled() else "the time of the stop ran out"})


def _notice_outcome(notice, issue, status, channel_id, sign):
    return {"event": "notice_outcome", "notice": notice, "issue": issue, "status": status,
            "channel": channel_id, "channelAnswer": sign}


def _end_seconds(channel):
    """What a call of the channel takes past its deadline: the end of its
    program, that of one left to run, and the unstage of its text. A program
    left to run is ended in this time only for the message about a stop,
    which sets the end of all of them (executors.py#end_by); one that
    carries the warning keeps its own limit, up to DETACHED_GRACE_SEC past
    the call."""
    unstage = channel.get("unstage")
    seconds = DETACHED_END_SEC if (channel.get("executor") or {}).get("detach") else _CALL_SLACK_SEC
    if unstage:
        seconds += (unstage.get("timeoutSec") or PROBE_TIMEOUT_SEC) + _CALL_SLACK_SEC
    return seconds


class _ReceiptGuard(Guard):
    """The guard of a stop receipt: no event, no ledger attempt, no cancel
    (the stop is already decided); the addressee is checked as for any
    send, within the receipt's deadline."""

    def __init__(self, pipeline, channel, timeout):
        Guard.__init__(self, pipeline, channel, None, timeout)

    def before_send(self):
        self.prepare()
        self.final()

    def prepare(self):
        # The order of every transfer: the check, the wait (and a stage),
        # then the last check (the agent of a PTY may change meanwhile) and
        # nothing that waits or goes to the network before the hand-over.
        self.check()
        self.wait_and_keep_the_call()

    def final(self):
        self.check()
        self.keep_the_call()

    def before_commit(self):
        try:
            self.check()
        except (AddresseeChanged, RefusedBeforeSend):
            return False
        return True


class ArgvDriver(object):
    """One call of the channel's executor (its program, or its request)
    carries the text."""

    def __init__(self, channel, executor):
        self.channel = channel
        self.executor = executor

    def send(self, text, guard):
        guard.before_send()
        spec = self.channel.get("executor") or {}
        if spec.get("type") not in ("argv", "http"):
            raise RefusedBeforeSend("executor %s is not available" % spec.get("type"))
        extra = {}
        if getattr(guard, "endpoint", None) is not None:
            extra["endpoint"] = guard.endpoint
        try:
            result = self.executor.call(spec, text, guard.call_timeout(), **extra)
        except ExecutorRefusal as exc:
            raise RefusedBeforeSend(exc.reason)
        # A receipt names the address the call went to: the variables the
        # executor ran with.
        return classify_result(self.channel.get("outcomes"), result, env=getattr(self.executor, "env", None))


class TwoStepDriver(object):
    """A step that may write the text (an insert) and a final step that
    submits it (Enter), each an argv executor with its own closed table
    (blind.py). The insert's table proves the text written (with or without
    a receipt) or a refusal; once written, the outcome is the driver's:
    before the final step it asks the guard, and a refused check means no
    final step and "unknown". A stage before the insert hands the text to
    the channel without writing it into the pane: it failing is a refusal
    before send; the unstage removes what it left when the insert did not
    take the text. No commit: the insert is the whole delivery. Every call
    of one transfer names the same {delivery}."""

    def __init__(self, channel, executor, insert, commit, stage=None, unstage=None):
        self.channel = channel
        self.executor = executor
        self.insert = insert
        self.commit = commit
        self.stage = stage
        self.unstage = unstage

    def _call(self, spec, text, guard, own=False):
        """One call within the attempt's deadline and the call's own
        timeout."""
        left = guard.remaining()
        return self.executor.call(spec, text, min(left, spec.get("timeoutSec") or left) if own else left)

    def send(self, text, guard):
        name = delivery_name()
        insert = with_delivery_name(self.insert["executor"], name)
        # ran: the stage was called (it may have left text behind); staged:
        # it said it carried the text; taken: the insert took it.
        state = {"ran": False, "staged": False, "taken": False, "sign": None}
        try:
            return self._send(text, guard, name, insert, state)
        finally:
            # Every way out after a stage whose text the insert did not take
            # removes it: a refusal, another addressee, one's own echo, a lost
            # attempt, a cancelled delivery, a stale poll or a stop alike.
            if self.unstage and state["ran"] and not state["taken"] and not self._unstage(name, guard) \
                    and state["staged"]:
                # Only a stage that carried the text can have left it: a
                # failed unstage after a failed stage proves nothing.
                self._left_behind(guard, state, sys.exc_info()[1])

    def _send(self, text, guard, name, insert, state):
        if not self.stage:
            guard.before_send()
        else:
            # The stage hands the text to the channel without writing it
            # into the pane; it may wait (its own timeout). So it goes
            # before the last check: check -> insert has no wait between.
            guard.prepare()
        if self.stage:
            state["ran"] = True
            try:
                staged = self._call(with_delivery_name(self.stage, name), text, guard, own=True)
            except ExecutorRefusal as exc:
                raise RefusedBeforeSend(exc.reason)
            if staged.timed_out or staged.exit_code != 0 or getattr(staged, "tree_failure", None):
                # The insert never ran: nothing reached the pane.
                raise RefusedBeforeSend("the stage of the text failed (%s)" % (
                    "timeout" if staged.timed_out else "exit code %s" % staged.exit_code))
            state["staged"] = True
            guard.stage_done = True
            # The stage carried the text: the insert takes what the stage
            # left (the buffer of this transfer), no text. The last check
            # and the access boundary come now, after the stage and right
            # before the insert; a refusal removes the staged text.
            text = ""
            guard.final()
        try:
            first = self.executor.call(insert, text, guard.call_timeout())
        except ExecutorRefusal as exc:
            raise RefusedBeforeSend(exc.reason)
        # The answers name the address the steps went to: the variables the
        # executor ran with, as for one call (ArgvDriver).
        env = getattr(self.executor, "env", None)
        outcome, sign = classify_result(self.insert.get("outcomes"), first, env=env)
        state["taken"] = outcome in (OUTCOME_INPUT_WRITTEN, OUTCOME_INPUT_NO_RECEIPT)
        if not state["taken"] or not self.commit:
            # The sign the journal keeps; a failed unstage marks it.
            state["sign"] = dict(sign or {})
            return outcome, state["sign"]
        if not guard.before_commit():
            return OUTCOME_UNKNOWN, {"commit": "withheld"}
        commit = with_delivery_name(self.commit["executor"], name)
        try:
            second = self._call(commit, self.commit.get("text", ""), guard, own=True)
        except (ExecutorRefusal, RefusedBeforeSend):
            return OUTCOME_UNKNOWN, {"commit": "notStarted"}
        return classify_result(self.commit.get("outcomes"), second, written=True,
                               env=getattr(self.executor, "env", None))

    def _left_behind(self, guard, state, exc):
        """The staged text of this transfer could not be removed: the sign
        of the outcome, the reason of a refusal and, on any other way out,
        a journal line say so."""
        if exc is None:
            if state["sign"] is not None:
                state["sign"]["unstage"] = "failed"
            return
        if isinstance(exc, RefusedBeforeSend):
            exc.reason = "%s; the staged text was not removed" % exc.reason
            exc.args = (exc.reason,)
            return
        journal = getattr(getattr(guard, "pipeline", None), "journal", None)
        if journal is not None:
            try:
                journal.lifecycle("staged_text_left", channel=self.channel.get("id"), cause=type(exc).__name__)
            except JournalUnavailable:
                pass

    def _unstage(self, name, guard):
        """Remove what the stage left. True when the call says it did (exit
        0 in its time); its answer changes no outcome, only the sign the
        journal keeps. Not called when the time of a stop by lost access is
        spent."""
        spec = with_delivery_name(self.unstage, name)
        timeout = spec.get("timeoutSec") or PROBE_TIMEOUT_SEC
        bound = getattr(guard, "cleanup_timeout", None)
        if bound is not None:
            timeout = bound(timeout)
        if timeout <= 0:
            return False
        try:
            result = self.executor.call(spec, "", timeout)
        except (ExecutorRefusal, OSError):
            return False
        return not result.timed_out and result.exit_code == 0 and not getattr(result, "tree_failure", None)


class DeliverySink(object):
    """The sink of a detached monitor: work() hands it every page."""

    def __init__(self, journal, token_file, doc, registry, env, ledger, executor, issue,
                 cancel=None, clock=None, drivers=None, idle_window_sec=None, exclusion=None):
        self.journal = journal
        self.token_file = token_file
        self.doc = doc
        self.registry = registry
        self.env = env
        self.ledger = ledger
        self.executor = executor
        # The secrets of the channels (the keys of the http channels) are
        # the journal's too: a preview that carries one is journaled
        # redacted (INV-6).
        secrets = getattr(executor, "secrets", None)
        if hasattr(secrets, "listen"):
            # The journal reads the one list of the monitor: a secret added
            # later is the journal's at once.
            secrets.listen(journal.add_secret)
        else:
            for secret in secrets or []:
                journal.add_secret(secret)
        self.issue = issue
        self.cancel = cancel or NoCancel()
        self.clock = clock or SystemClock()
        # Drivers by channel id; a channel without one gets an ArgvDriver.
        self.drivers = dict(drivers or {})
        self.idle_window = TOKEN_IDLE_SEC if idle_window_sec is None else idle_window_sec
        # The chosen channel, then the non-blind ones the preflight found
        # after it (a forced channel has none): a blind channel is never a
        # fallback (INV-3).
        self.channels = [doc.get("channel")] + [c for c in doc.get("fallbacks") or []
                                                if not registry.is_blind(c)]
        self.identity = doc.get("identity") or {}
        # The exclusion in force (echo.py), shared with the polls that read
        # it again; None applies none.
        self.exclusion = as_exclusion(exclusion) if exclusion is not None else None
        # Channels whose budget ran out: a delivery by one writes recovered.
        self.failing = set()
        # (event id, channel id) of events a channel refused as too long (a
        # shortening row of its table): that channel's next call carries
        # them, and the events that join them, in the minimal form.
        self._shorten = set()
        # After "addressee changed" the process writes only the journal.
        self.journal_only = False
        # Set when a delivery's outcome says the addressee has ended (Zavod's
        # caller_not_in_roster): the monitor stops once the page is done.
        self.gone = False
        # Set once the ledger could not be used: no external delivery.
        self.ledger_off = False
        self._said = set()
        self._tails_at = None
        # The answer of the last refusal before send, for channel_failing.
        self._last_refusal = None
        # Ids of the current page whose journal line goes without the
        # preview (kept in the state with the outcomes).
        self._redacted = set()
        # A page left undone by the journal, (cursor, notifications): a stop
        # by lost access closes it (end_open_page).
        self._open = None
        # The observer of the end of the token (expiry.py#ExpiryWatch), set
        # by the working loop; None warns about nothing.
        self.watch = None
        # An attempt to warn is under way; and with external delivery off,
        # the journal took the full message.
        self._warning = False
        self._warned_off = False

    # --- lines ----------------------------------------------------------------

    def lifecycle(self, line, rejected_cursor=None):
        fields = dict(line)
        event = fields.pop("event")
        try:
            self.journal.lifecycle(event, **fields)
            if rejected_cursor is not None:
                # The events between the rejected cursor and the new start
                # have no line of their own: one summary says so.
                self.journal.summary_cursor_reset(rejected_cursor)
        except JournalUnavailable:
            pass

    def cursor_reset(self, line, cursor):
        self.lifecycle(line, rejected_cursor=cursor)

    def _ledger_down(self):
        """The ledger refused: no external delivery from now on."""
        self.ledger_off = True
        self._degraded_once("state_unavailable",
                            action="The ledger of deliveries cannot be used; events of issue %s "
                                   "go only to the journal." % self.issue)

    def access_loss(self):
        """The AccessLoss of the stop answer the cancel signal got, or
        None."""
        return getattr(self.cancel, "loss", None)

    def _ledger_step(self, step, *args, wait=None):
        """A step of the ledger whose refusal turns external delivery off;
        returns its value, or None when it was refused. Once access is lost
        its wait for ledger.lock is bounded (wait, when given, in its own
        way), and a lock held for all of it is no refusal of the ledger:
        delivery stays on."""
        try:
            return step(*args, wait=self.access_loss() if wait is None else wait)
        except LedgerBusy:
            return None
        except LedgerUnavailable:
            self._ledger_down()
            return None

    def _degraded_once(self, cause, **fields):
        if cause in self._said:
            return
        self._said.add(cause)
        self.lifecycle(dict(fields, event="degraded", cause=cause, issue=self.issue))

    # --- checks -----------------------------------------------------------------

    def check_addressee(self, channel, timeout=None, guard=None):
        """INV-4 before a transfer: the agent process of the preflight for a
        terminal channel (alive, same start; in the foreground where the
        record asks), the address of the preflight - the call takes its
        address from the environment of this run, which must still name the
        addressee the preflight saw (value and qualifiers) - and the
        record's own check where it has one, run within timeout. An http
        channel with an endpoint file reads it once per attempt (kept on
        guard), and the check and the request of the attempt go to that one
        end. An end other than the preflight's is a refusal before send, not
        another addressee: the addressee is the session the channel names,
        and the channel tells no other incarnation of it by its end; the
        next attempt reads the file again."""
        http = (channel.get("executor") or {}).get("http") or {}
        endpoint = None
        if http.get("endpointFile"):
            endpoint = getattr(guard, "endpoint", None)
            if endpoint is None:
                try:
                    endpoint = read_endpoint(http, self.env)
                except ExecutorRefusal as exc:
                    raise RefusedBeforeSend(exc.reason)
                if guard is not None:
                    guard.endpoint = endpoint
                # A password registered after the start is a secret of the
                # monitor from now on: the journal and the texts drop it.
                if endpoint[2] and endpoint[2] not in self.executor.secrets:
                    self.executor.secrets.append(endpoint[2])
                    if not hasattr(self.executor.secrets, "listen"):
                        self.journal.add_secret(endpoint[2])
            if ((self.doc or {}).get("endpoints") or {}).get(channel.get("id")) != endpoint[0]:
                raise RefusedBeforeSend("the service is registered at another end than the preflight's")
        for a in self.identity.get("addresses") or []:
            if a.get("channel") != channel.get("id"):
                continue
            if a.get("env") and self.env.get(a["env"], "") != a.get("value"):
                raise AddresseeChanged()
            address = channel.get("address") or {}
            paths, defaults = address.get("qualifierPaths"), address.get("qualifierDefaults")
            for q in a.get("qualifiers") or []:
                if len(q) == 2 and qualifier_value(q[0], self.env, paths, defaults) != q[1]:
                    raise AddresseeChanged()
        check = channel.get("addressee") or {}
        # The record's own check goes first: it calls a program or a server
        # and may wait. The last observation before the hand-over is local
        # (the agent process, its terminal, the foreground), so nothing that
        # waits stands between it and the insert or Enter (one order for
        # every channel).
        command = check.get("command")
        if command:
            limit = _CHECK_SEC if timeout is None else min(_CHECK_SEC, timeout)
            try:
                if command.get("httpGet"):
                    # A GET with the address and authentication of the
                    # channel's http executor; no program runs.
                    http = (channel.get("executor") or {}).get("http") or {}
                    result = HTTPExecutor(self.env, self.executor.secrets).get(http, command["httpGet"], limit,
                                                                               endpoint=endpoint)
                    if getattr(result, "error", None) is not None:
                        raise RefusedBeforeSend("the addressee check failed (%s)" % result.error)
                else:
                    env = child_env(self.env, self.executor.secrets, getattr(self.executor, "drop", ()))
                    argv = self._program(expand_argv(command.get("argv") or [], env))
                    result = run_program(argv, env, None, limit, self.executor.secrets)
            except ExecutorRefusal as exc:
                raise RefusedBeforeSend(exc.reason)
            verdict = None
            if not result.timed_out:
                for row in command.get("results") or []:
                    if outcome_sign_matches(row.get("match") or {}, exit_code=getattr(result, "exit_code", None),
                                            doc=result.json, http_status=getattr(result, "http_status", None),
                                            stderr=getattr(result, "sign_stderr", None), env=self.env):
                        verdict = row.get("result")
                        break
            # Only "same" hands over (INV-4): "changed" is another
            # addressee; anything else - a session the channel does not find
            # among them, a timeout, a failed check, an answer the table does
            # not know - is a refusal before send within the budget of INV-8,
            # then the next channel or the journal ("Addressee and check",
            # item 4). Only an outcome of a delivery (Zavod's
            # caller_not_in_roster) ends the addressee.
            if verdict == "changed":
                raise AddresseeChanged()
            if verdict != "same":
                raise RefusedBeforeSend("the addressee check gave no answer of its table")
            # The values the preflight saw (its process incarnation), a path
            # it saw absent absent again: anything else, or no saved value,
            # is another addressee.
            saved = dict((p, v) for p, v in ((self.identity.get("captures") or {}).get(channel.get("id")) or []))
            for path in command.get("capture") or []:
                if path not in saved or result.timed_out or result.json is None or \
                        capture_value(result.json, path) != saved[path]:
                    raise AddresseeChanged()
        # The local observation, last.
        mode = check.get("process")
        if mode in ("alive", "foreground"):
            process = self.identity.get("process")
            if not process:
                raise AddresseeChanged()
            try:
                info = current_platform().process_info(process[0])
            except PlatformRefusal:
                info = None
            if info is None or info.start != process[1]:
                raise AddresseeChanged()
            if channel.get("blind"):
                # The agent sits on the terminal of the bound pane (P-8). The
                # same process on another terminal is not in the foreground
                # of the pane ("Addressee and check", item 4): a refusal
                # before send, retried within the budget of INV-8.
                pane = ((self.doc or {}).get("binding") or {}).get("pane") or {}
                if pane.get("tty") is None or getattr(info, "tty", None) != pane.get("tty"):
                    raise RefusedBeforeSend("the agent process is not on the terminal of its pane")
            if mode == "foreground" and not info.foreground():
                raise RefusedBeforeSend("the agent process is not in the foreground")
        life = check.get("rootLife")
        if life:
            self._check_root_life(channel, life)

    def _program(self, argv):
        """argv with its program as the preflight found it (preflight.json
        "programs": a path under the home directory, the agent's own
        executable, the program a variable names)."""
        programs = getattr(self.executor, "programs", None)
        if programs is None:
            # An executor without the programs of the preflight runs no
            # check by a bare name.
            raise RefusedBeforeSend("no programs of the preflight")
        if argv and argv[0] in programs:
            argv = [programs[argv[0]]] + list(argv[1:])
        elif getattr(self.executor, "strict", False):
            raise RefusedBeforeSend("program %s is not one the preflight found" % (argv[0] if argv else ""))
        return argv

    def _check_root_life(self, channel, life):
        """The root process of the addressee lives the life the preflight saw
        (the qualifiers of its address): alive, with the same start and boot
        id. Its start, as the host records it, is field 22 of
        /proc/<pid>/stat with the boot id of the system, the form of the
        start of the Linux platform layer. Another life, or one that cannot
        be read, is a changed addressee."""
        saved = {}
        for a in self.identity.get("addresses") or []:
            if a.get("channel") == channel.get("id"):
                saved.update((q[0], q[1]) for q in a.get("qualifiers") or [] if len(q) == 2)
        pid, start, boot = (saved.get(life.get(k), "") for k in ("pidEnv", "startEnv", "bootIdEnv"))
        if not (pid.isdigit() and start and boot):
            raise AddresseeChanged()
        try:
            info = current_platform().process_info(int(pid))
        except PlatformRefusal:
            info = None
        if info is None or info.start != "%s:%s" % (boot, start):
            raise AddresseeChanged()

    def _same_process(self, channel):
        """For a channel that checks the agent process: it is still the
        process of the preflight (same pid and start). True for a channel
        that does not check it."""
        if (channel.get("addressee") or {}).get("process") not in ("alive", "foreground"):
            return True
        process = self.identity.get("process")
        if not process:
            return False
        try:
            info = current_platform().process_info(process[0])
        except PlatformRefusal:
            return False
        return info is not None and info.start == process[1]

    def wait_idle(self, channel, timeout):
        """The idle wait of a record that runs a command for it: exit code 0
        means idle; anything else, or no answer in time, is a refusal before
        send (the agent is busy)."""
        idle = channel.get("idle") or {}
        if idle.get("type") != "argv":
            return
        try:
            env = child_env(self.env, self.executor.secrets, getattr(self.executor, "drop", ()))
            argv = self._program(expand_argv(idle.get("argv") or [], env))
            result = run_program(argv, env, None, min(idle.get("timeoutSec") or timeout, timeout),
                                 self.executor.secrets)
        except ExecutorRefusal as exc:
            raise RefusedBeforeSend(exc.reason)
        if result.timed_out or result.exit_code != 0:
            raise RefusedBeforeSend("the agent is not idle")

    def _wait(self, until):
        """Sleep until the time until, checking the cancel signal. Returns
        earlier when a poll says that a warning is due, to which an event
        yields."""
        while True:
            reason = self.cancel.check()
            if reason is not None:
                raise DeliveryCancelled(reason)
            left = until - self.clock.now()
            if left <= 0 or self.warning_due():
                return
            self.clock.sleep(min(WAIT_STEP_SEC, left))

    def _maybe_append_tails(self):
        now = self.clock.now()
        if self._tails_at is not None and now - self._tails_at < TAILS_EVERY_SEC:
            return
        self._tails_at = now
        try:
            append_tails(self.env)
        except LedgerUnavailable:
            pass

    def taken_over(self):
        """A runner that writes only the journal (its addressee changed)
        hands over to a successor that waits for its lock (takeover.py)."""
        return self.journal_only and takeover_requested(self.token_file, self.doc.get("preflightId"))

    def note_poll_ok(self):
        """A successful poll of the working loop (the access boundary)."""
        if hasattr(self.cancel, "note_ok"):
            self.cancel.note_ok()

    # --- the page -------------------------------------------------------------

    def page(self, cursor, notifications):
        """Carry every event of the page to an outcome. Raises
        JournalUnavailable (the page is not done: the cursor stays), or Stop
        when access is lost or the addressee has ended: the waiting events
        get their outcome first (finalize.py)."""
        if hasattr(self.cancel, "cursor"):
            # A poll during a wait asks from the last fixed outcome.
            self.cancel.cursor = cursor
        state = {"pending": []}
        self._open = (cursor, notifications)
        try:
            self._page(cursor, notifications, state)
        except JournalUnavailable:
            # Undone: the same page comes again, or a stop closes it.
            raise
        except DeliveryCancelled as exc:
            self._open = None
            outcomes, journaled = state["outcomes"], state["journaled"]
            waiting = [n for n in state["pending"] if str(n["id"]) not in outcomes]
            # Outcomes fixed on this page but not in the journal yet (it
            # refused their line) go with the stop too, without the preview,
            # into the journal or the deferred tail.
            byid = dict((str(n["id"]), n) for n in notifications if isinstance(n, dict) and n.get("id") is not None)
            known = [(byid[eid], status) for eid, status in sorted(outcomes.items())
                     if eid not in journaled and eid in byid]
            loss = self.access_loss()
            close_waiting(self, cursor, outcomes, journaled, waiting, OUTCOME_ACCESS_LOST, exc.reason, known=known,
                          loss=loss)
            raise access_stop(exc.reason, loss)
        self._open = None
        if self.gone:
            outcomes, journaled = state["outcomes"], state["journaled"]
            waiting = [n for n in state["pending"] if str(n["id"]) not in outcomes]
            close_waiting(self, cursor, outcomes, journaled, waiting, OUTCOME_ADDRESSEE_GONE, "addressee_gone")
            raise Stop("addressee_gone", delete_token=True)

    def _page(self, cursor, notifications, state):
        self._maybe_append_tails()
        events = [n for n in notifications if isinstance(n, dict) and n.get("id") is not None]
        outcomes, journaled = load_page_outcomes(self.token_file, cursor)
        self._redacted = load_page_redacted(self.token_file, cursor)
        state["outcomes"], state["journaled"] = outcomes, journaled
        state["pending"] = [n for n in events if str(n["id"]) not in outcomes]
        # A journal that takes no write holds the events, not the warning.
        self._warn(cursor)
        if self.gone:
            return
        byid = dict((str(n["id"]), n) for n in events)
        # Outcomes the ledger and the state hold but the journal does not
        # yet: they come first after the journal is back, with the preview
        # decision they were given.
        for eid, status in list(outcomes.items()):
            if eid not in journaled and eid in byid:
                self._journal(cursor, outcomes, journaled, byid[eid], status, None, None,
                              with_preview=eid not in self._redacted)
        pending = list(state["pending"])
        step = dict((str(n["id"]), 0) for n in pending)
        reason = self.cancel.check()
        if reason is not None:
            raise DeliveryCancelled(reason)
        while pending:
            self._warn(cursor)
            if self.gone:
                return
            pending = self._own_echo(cursor, outcomes, journaled, pending)
            if not pending:
                return
            if self.journal_only or self.ledger_off:
                for n in pending:
                    self._close(cursor, outcomes, journaled, n, JOURNAL_ONLY_STATUS, None, None)
                return
            head = pending[0]
            index = step[str(head["id"])]
            if index >= len(self.channels):
                # Every channel ran out of its budget for this event.
                self._close(cursor, outcomes, journaled, head, OUTCOME_REFUSED, None, None)
                pending.pop(0)
                continue
            channel_id = self.channels[index]
            channel = self.registry.channel(channel_id) or {}
            group = [n for n in pending if step[str(n["id"])] == index]
            limit, unit = _line_limit(channel)
            text, count = self._text(channel, group, limit, unit, False)
            if text is None:
                step[str(head["id"])] = index + 1
                if index + 1 >= len(self.channels):
                    self._ledger_step(self.ledger.record, [str(head["id"])], OUTCOME_UNFIT, channel_id)
                    self._close(cursor, outcomes, journaled, head, OUTCOME_UNFIT, channel_id, None)
                    pending.pop(0)
                continue
            batch = group[:count]
            # The attempt begin publishes is owned from the moment begin hands
            # it over (owner) to its release, on every path - a stop signal
            # right after begin returns included: one that ends before the
            # text was handed over and before its end was written is
            # withdrawn (P-11).
            owner = []
            try:
                try:
                    decision = self.ledger.begin([{"id": str(n["id"]), "session": n.get("actorSessionId")}
                                                  for n in batch], channel_id, owner=owner)
                except LedgerUnavailable:
                    self._ledger_down()
                    continue
                attempt = decision.attempt
                done = set()
                for eid, status in decision.closed.items():
                    self._close(cursor, outcomes, journaled, byid[eid], status, channel_id, None)
                    done.add(eid)
                for eid, rec in decision.own.items():
                    self._close(cursor, outcomes, journaled, byid[eid], rec.get("outcome"), rec.get("channel"),
                                None)
                    done.add(eid)
                pending = [n for n in pending if str(n["id"]) not in done]
                if attempt is None:
                    if decision.wait_until is not None:
                        self._wait(decision.wait_until)
                    elif decision.pending:
                        self._wait(self.clock.now() + WAIT_STEP_SEC)
                    continue
                try:
                    self._deliver(cursor, outcomes, journaled, attempt, channel_id, channel,
                                  [byid[e] for e in decision.published], step)
                except LedgerUnavailable:
                    # The ledger refused a step. Before the hand-over
                    # nothing reached the channel: the attempt is withdrawn.
                    # After it the text may have: the record stays
                    # "delivering" and its recovery gives "unknown" (INV-9).
                    if not attempt.handed:
                        self._ledger_step(attempt.abandon)
                    self._ledger_down()
                pending = [n for n in pending if str(n["id"]) not in outcomes]
            except BaseException:
                held = owner[0] if owner else None
                if held is not None and not held.settled and not held.handed:
                    try:
                        held.abandon(wait=self.access_loss())
                    except LedgerUnavailable:
                        pass
                raise
            finally:
                if owner:
                    owner[0].release()

    def _own_echo(self, cursor, outcomes, journaled, pending):
        """Give the events of the excluded session among those not yet handed
        to a channel the outcome "own echo" (US-13): the value in force now,
        which a poll during a wait may have changed. Returns the rest."""
        if self.exclusion is None:
            return pending
        own = [n for n in pending if self.exclusion.own(n)]
        if not own:
            return pending
        if not self.ledger_off:
            self._ledger_step(self.ledger.record, [str(n["id"]) for n in own], OUTCOME_OWN_ECHO, None)
        self._close_batch(cursor, outcomes, journaled, own, OUTCOME_OWN_ECHO, None, None)
        return [n for n in pending if str(n["id"]) not in outcomes]

    def _text(self, channel, batch, limit, unit, minimal):
        """(text, count) of a batch by the one formatter the channel takes:
        the reservation of an attempt and its text are sized by the same
        one. A batch program of Windows gets no untrusted text (US-11): the
        id-only form, or no text at all (a refusal before send)."""
        if channel_takes_ids_only(channel, self.doc.get("programs"), self.env):
            text, count, _ = ids_only_batch(batch, limit, unit)
        else:
            text, count, _ = plain_batch(batch, limit, unit, channel.get("textNotes"), minimal)
        return text, count

    def _deliver(self, cursor, outcomes, journaled, attempt, channel_id, channel, batch, step):
        now = self.clock.now()
        deadline = (attempt.first_call if attempt.first_call is not None else now) + self.idle_window
        if attempt.calls >= MAX_CALLS or (attempt.calls and now >= deadline):
            self._ledger_step(attempt.finish, OUTCOME_REFUSED)
            attempt.release()
            self._exhausted(channel_id, batch, step)
            return
        if attempt.calls:
            due = (attempt.last_call or now) + RETRY_DELAYS_SEC[attempt.calls - 1]
            if due > now:
                self._ledger_step(attempt.abandon)
                attempt.release()
                if due >= deadline:
                    self._exhausted(channel_id, batch, step)
                    return
                self._wait(due)
                return
        # The attempt's time is the idle wait's own plus the call's own, so
        # a long wait leaves the call its whole timeout (or no call).
        timeout = min(_attempt_seconds(channel, self.idle_window), deadline - now)
        if len(batch) < len(attempt.events):
            batch = [n for n in batch if str(n["id"]) in attempt.events]
        limit, unit = _line_limit(channel)
        # A channel that refused an event as too long gets it, and the
        # events that join it in a batch, in the minimal form.
        minimal = any((str(n["id"]), channel_id) in self._shorten for n in batch)
        text, count = self._text(channel, batch, limit, unit, minimal)
        if text is not None and count < len(batch):
            # The text must carry every event the attempt holds, or a
            # delivered outcome would be written for events it never
            # carried (INV-1): nothing is handed over.
            text = None
        guard = Guard(self, channel, attempt, timeout, batch)
        driver = self.drivers.get(channel_id) or channel_driver(channel, self.executor)
        try:
            if text is None:
                raise RefusedBeforeSend("no text of this channel carries the batch")
            outcome, sign = driver.send(text, guard)
        except PollStale:
            self._ledger_step(attempt.abandon)
            self._wait(self.clock.now() + WAIT_STEP_SEC)
            return
        except WarningDue:
            # Not a call of the channel: the page loop warns, then takes the
            # same events again with the budget they had.
            self._ledger_step(attempt.abandon)
            return
        except EchoNow:
            # The page loop gives those events "own echo" and sends the rest.
            self._ledger_step(attempt.abandon)
            return
        except RefusedBeforeSend as exc:
            outcome, sign = OUTCOME_REFUSED, {_NOT_SENT: exc.reason}
        except AddresseeChanged:
            outcome, sign = "addressee-changed", {_NOT_SENT: "addressee changed"}
        except DeliveryCancelled:
            self._ledger_step(attempt.abandon)
            raise
        except AttemptLost:
            # Another attempt holds an event of the batch (addressees
            # merged): nothing was handed over; the events wait for it.
            self._ledger_step(attempt.abandon)
            return
        except (StopSignal, Exception) as exc:
            # A stop (or an error) while the channel may have the text:
            # unknown, never a second send (INV-9) - in the ledger, the
            # state and the journal before the stop goes on, so its
            # receipt never comes before this outcome.
            if not guard.handed:
                # Before the hand-over: nothing reached the channel.
                self._ledger_step(attempt.abandon)
                raise
            if isinstance(exc, (LedgerUnavailable, JournalUnavailable)):
                raise
            self._ledger_step(attempt.finish, OUTCOME_UNKNOWN)
            self._close_unsure(cursor, outcomes, journaled, batch, channel_id)
            raise
        changed = outcome == "addressee-changed"
        if not changed and outcome != OUTCOME_REFUSED and not self._same_process(channel):
            # The agent process changed while a one-step call ran: the
            # text may have reached another process ("unknown", never
            # sent again), later events go to the journal.
            changed = True
        if guard.changed:
            # Another addressee before the final step: the text was
            # written, not submitted.
            changed = True
        if changed:
            # Not sent; the event's outcome is "unknown" (the table of
            # outcomes), later events go to the journal.
            outcome = OUTCOME_UNKNOWN
        # The call was made: its outcome stands even when the ledger
        # refuses to take it.
        burst = self._ledger_step(attempt.finish, outcome)
        # The owner of the attempt (_page) releases it, after a withdrawal
        # when nothing was handed over.
        if burst:
            self.lifecycle({"event": "degraded", "cause": "single_session_burst", "issue": self.issue,
                            "actorSessionId": batch[0].get("actorSessionId")})
        if outcome == OUTCOME_REFUSED:
            # Kept pending: the next turn calls again when due, or switches.
            self._last_refusal = sign
            if any(row.get("shorten") and row.get("match") == sign for row in channel.get("outcomes") or []):
                # Too long for the channel: the next call carries the
                # minimal form; refused again, the budget goes on (INV-8).
                self._shorten.update((str(n["id"]), channel_id) for n in batch)
            return
        if guard.cancel_reason is not None:
            # A stop answer withheld the final step: it wins over the rest of
            # the page (US-12), once this batch has its outcome - as far as
            # the state and the journal take it: a refusal of either does
            # not turn the stop by lost access into another stop.
            try:
                self._close_batch(cursor, outcomes, journaled, batch, outcome, channel_id, sign,
                                  with_preview=False)
            except (OSError, PlatformRefusal, JournalUnavailable):
                pass
            raise DeliveryCancelled(guard.cancel_reason)
        self._close_batch(cursor, outcomes, journaled, batch, outcome, channel_id, sign,
                          with_preview=not guard.access_lost)
        if outcome == OUTCOME_ADDRESSEE_GONE:
            # The stop follows when the page loop returns (page()).
            self.gone = True
        elif changed:
            self._addressee_changed()
        elif outcome == OUTCOME_UNKNOWN:
            self.lifecycle({"event": "degraded", "cause": "delivery_unknown", "issue": self.issue,
                            "channel": channel_id, "notificationIds": [n["id"] for n in batch]})
        elif outcome in DELIVERED_OUTCOMES and channel_id in self.failing:
            self.failing.discard(channel_id)
            self.lifecycle({"event": "recovered", "issue": self.issue, "channel": channel_id})

    def _addressee_changed(self):
        """Another addressee: this process sends nothing outside any more."""
        self.journal_only = True
        try:
            # The mark lets a new preflight of this token in while this
            # runner lives (takeover.py).
            mark_addressee_changed(self.token_file, self.doc.get("preflightId"))
        except (OSError, PlatformRefusal):
            pass
        self._degraded_once("addressee_changed",
                            action="The addressee of the monitor of issue %s is not the one its "
                                   "preflight saw: events go only to the journal. Run the preflight "
                                   "again, then the working command it prints, to take the monitor "
                                   "over." % self.issue)

    # --- the messages about the token --------------------------------------------

    def _off(self):
        return self.journal_only or self.ledger_off

    def warning_due(self):
        """Whether an event has to wait for the warning."""
        return self.watch is not None and not self._warning and not self._off() and self.watch.due()

    def _warn(self, cursor):
        """Announce the end of the token when that is due (the table at the
        top of this part). cursor is that of the last closed page. Raises
        DeliveryCancelled when access is lost meanwhile. After it the warning
        is not due, or external delivery is off, or the addressee is
        gone."""
        watch = self.watch
        if watch is None or self.gone or not watch.expected():
            return
        unsure = watch.unsure_of(self.ledger.addressee())
        if unsure is not None and unsure["retried"] and not self._off():
            # A run before this one began the repeat and did not live to
            # its end: whether it was handed over is not known.
            watch.conclude()
            return
        if not watch.due():
            return
        message = ExpiringMessage(self.issue, watch.ends_at, cursor, os.path.basename(self.journal.path),
                                  env=self.env, secrets=list(getattr(self.executor, "secrets", None) or []))
        if self._off():
            self._warned_off = self._warned_off or watch.recorded(self.journal, message)
            return
        channels = self.channels
        if unsure is not None and unsure["channel"] in channels:
            channels = [unsure["channel"]]
        self._warning = True
        try:
            watch.recorded(self.journal, message)
            for channel_id in channels:
                if self._notice_by(channel_id, _Warning(self, message, unsure is not None)):
                    return
            watch.refused()
        finally:
            self._warning = False

    def stop_notice(self, outcome, record):
        """The one message about a stop by lost access (outcome, a Stop; the
        header of this part). record tells whether the journal holds its
        full line. Returns the line of what became of it, or None when
        external delivery is off. It never raises: the end goes on whatever
        a channel does."""
        if self._off():
            return None
        message = lost_access_message(outcome, self.issue, self.token_file, env=self.env,
                                      secrets=list(getattr(self.executor, "secrets", None) or []))
        notice = _StopNotice(self, message, record, outcome.loss)
        channel_id = None
        try:
            for channel_id in self.channels:
                if self._notice_by(channel_id, notice):
                    break
        except Exception:
            log_stderr("monitor runner: the message about the stop failed\n" + traceback.format_exc())
            if notice.outcome is None:
                notice.said(OUTCOME_REFUSED, channel_id, {_NOT_SENT: "an unexpected error"})
        return notice.outcome

    def _notice_text(self, channel, notice, below):
        """The text of the message in the first form this channel takes, or
        None; below: a size the channel refused as too long, or None."""
        limit, unit = _line_limit(channel)
        if below is not None:
            limit = below - 1
        batch = channel_takes_ids_only(channel, self.doc.get("programs"), self.env)
        # The notes of the channel go with every text but that of a batch
        # program.
        notes = "" if batch else "".join(" " + clean(n) for n in channel.get("textNotes") or [])
        if limit is not None:
            limit -= measure(notes, unit)
        _, text = choose_text(notice.message, limit, unit, batch, notice.record)
        return None if text is None else text + notes

    def _notice_by(self, channel_id, notice):
        """The message by one channel within the budget of INV-8; the repeat
        of a warning is one call. True when the sending has ended here, False
        when the next channel is to take the message."""
        channel = self.registry.channel(channel_id) or {}
        driver = self.drivers.get(channel_id) or channel_driver(channel, self.executor)
        unit = _line_limit(channel)[1]
        calls, first, last, sign, below = 0, None, None, None, None
        # Whether the last thing in the way was another's turn, not a refusal.
        waiting = False
        while not notice.over(channel):
            text = self._notice_text(channel, notice, below)
            if text is None:
                notice.said(OUTCOME_REFUSED if calls else OUTCOME_UNFIT, channel_id, sign)
                return False
            now = self.clock.now()
            deadline = (now if first is None else first) + self.idle_window
            if calls:
                due = last + RETRY_DELAYS_SEC[calls - 1] if calls < MAX_CALLS else deadline
                if due >= deadline or now >= deadline:
                    notice.said(OUTCOME_REFUSED, channel_id, sign)
                    return False
                if due > now:
                    notice.wait(channel, due)
                    continue
            timeout = min(_attempt_seconds(channel, PROBE_TIMEOUT_SEC), deadline - now)
            until = refusal = None
            owner = []
            try:
                try:
                    decision = self.ledger.hold(timeout + _hold_margin(channel), channel_id, owner=owner,
                                                wait=notice.lock_wait)
                    until = decision.wait_until
                    if decision.attempt is not None:
                        refusal = self._send_notice(channel_id, channel, driver, decision.attempt, text, timeout,
                                                    notice)
                        if refusal is True:
                            return True
                except LedgerBusy:
                    # Another held ledger.lock for as long as this message
                    # may wait for it: no call was made.
                    if owner:
                        self._ledger_step(owner[0].abandon, wait=notice.end_wait())
                except LedgerUnavailable:
                    # Only a step before the hand-over raises it.
                    if owner:
                        self._ledger_step(owner[0].abandon, wait=notice.end_wait())
                    self._ledger_down()
                    return True
            except BaseException:
                if owner and not owner[0].settled and not owner[0].handed:
                    try:
                        owner[0].abandon(wait=notice.end_wait())
                    except LedgerUnavailable:
                        pass
                raise
            finally:
                if owner:
                    owner[0].release()
            if self._off():
                return True
            waiting = refusal is None
            if waiting:
                # No call was made: the window, another attempt or the poll
                # is waited for.
                notice.wait(channel, self.clock.now() + WAIT_STEP_SEC if until is None else until)
                continue
            sign = refusal
            if any(row.get("shorten") and row.get("match") == sign for row in channel.get("outcomes") or []):
                below = measure(text, unit)
            calls += 1
            last = owner[0].last_call if owner[0].last_call is not None else self.clock.now()
            first = last if first is None else first
        # The next channel may need less time past its call than this one.
        notice.unsent(channel_id, waiting, sign)
        return notice.ended()

    def _send_notice(self, channel_id, channel, driver, hold, text, timeout, notice):
        """One call of the channel with the message. Returns True when the
        sending has ended, None when no call was made and it waits, else the
        answer sign of a refusal before send."""
        guard = notice.guard(self, channel, hold, timeout, notice)
        try:
            outcome, sign = driver.send(text, guard)
        except (PollStale, AttemptLost, NoticeWithdrawn):
            self._ledger_step(hold.abandon, wait=notice.end_wait())
            return None
        except RefusedBeforeSend as exc:
            outcome, sign = OUTCOME_REFUSED, {_NOT_SENT: exc.reason}
        except AddresseeChanged:
            self._ledger_step(hold.abandon, wait=notice.end_wait())
            notice.said("addressee-changed", channel_id, {_NOT_SENT: "addressee changed"})
            notice.addressee_changed()
            return True
        except (StopSignal, Exception) as exc:
            if not guard.handed or isinstance(exc, LedgerUnavailable):
                raise
            # A stop while the channel may have the text.
            notice.note(OUTCOME_UNKNOWN, channel_id)
            self._ledger_step(hold.finish, OUTCOME_UNKNOWN, wait=notice.end_wait())
            notice.said(OUTCOME_UNKNOWN, channel_id, {"interrupted": True})
            raise
        if outcome == OUTCOME_ADDRESSEE_GONE:
            # The stop follows when the page loop returns (page()).
            self.gone = True
            self._ledger_step(hold.finish, outcome, wait=notice.end_wait())
            notice.said(outcome, channel_id, sign)
            return True
        changed = outcome != OUTCOME_REFUSED and (guard.changed or outcome == "addressee-changed"
                                                  or not self._same_process(channel))
        if changed:
            outcome = OUTCOME_UNKNOWN
        notice.note(outcome, channel_id, changed)
        self._ledger_step(hold.finish, outcome, wait=notice.end_wait())
        if outcome == OUTCOME_REFUSED and not notice.retry:
            return sign or {}
        notice.said(outcome, channel_id, sign)
        if changed:
            notice.addressee_changed()
        if guard.cancel_reason is not None:
            raise DeliveryCancelled(guard.cancel_reason)
        return True

    def receipt(self, text, short=None):
        """The receipt of a stop that keeps access (US-12): one text by the
        first channel of the preflight, after the addressee check, within
        the budget of INV-8 and the channel's limit of a text (short, the
        shortest form with its action, when text is over it; neither fits:
        no receipt). A failure leaves only the journal line. A monitor whose
        ledger is off, or that writes only the journal (another addressee),
        sends nothing outside: the journal line is the receipt."""
        if self.ledger_off or self.journal_only:
            return
        known = getattr(self.cancel, "known", None)
        if known is not None and known() is not None:
            # Access is known to be lost: a stop for another reason (a
            # signal, an error) after it sends nothing outside.
            return
        channel_id = self.channels[0]
        channel = self.registry.channel(channel_id) or {}
        notes = [clean(n) for n in channel.get("textNotes") or []]
        if notes:
            # The notes of the channel go with every text it delivers.
            text = " ".join([text] + notes)
            short = " ".join([short] + notes) if short is not None else None
        limit, unit = _line_limit(channel)
        if limit is not None and measure(text, unit) > limit:
            if short is None or measure(short, unit) > limit:
                return
            text = short
        driver = self.drivers.get(channel_id) or channel_driver(channel, self.executor)
        start = self.clock.now()
        for calls in range(MAX_CALLS):
            if calls:
                due = start + sum(RETRY_DELAYS_SEC[:calls])
                if due - start >= self.idle_window:
                    return
                while self.clock.now() < due:
                    self.clock.sleep(min(WAIT_STEP_SEC, due - self.clock.now()))
            # Every call within what is left of the idle window (INV-8).
            left = start + self.idle_window - self.clock.now()
            if left <= 0:
                return
            guard = _ReceiptGuard(self, channel, min(_attempt_seconds(channel, PROBE_TIMEOUT_SEC), left))
            try:
                outcome, _ = driver.send(text, guard)
            except (RefusedBeforeSend, PollStale):
                continue
            except (AddresseeChanged, DeliveryCancelled):
                return
            if outcome != OUTCOME_REFUSED:
                return

    def _exhausted(self, channel_id, batch, step):
        """The budget of the channel ran out for the batch: one
        channel_failing for this switch, the events move to the next
        channel."""
        self.failing.add(channel_id)
        self.lifecycle({"event": "degraded", "cause": "channel_failing", "issue": self.issue,
                        "channel": channel_id, "lastAnswer": self._last_refusal})
        for n in batch:
            step[str(n["id"])] += 1

    def _close_unsure(self, cursor, outcomes, journaled, batch, channel_id):
        """The batch of a call a stop interrupted: unknown, as far as the
        state and the journal take it (what they refuse, the next start
        recovers from the ledger)."""
        try:
            self._close_batch(cursor, outcomes, journaled, batch, OUTCOME_UNKNOWN, channel_id, {"interrupted": True})
        except (JournalUnavailable, OSError, PlatformRefusal):
            pass

    def _close_batch(self, cursor, outcomes, journaled, batch, status, channel, sign, with_preview=True):
        """The outcome of a batch the ledger took in one record: every event
        into the state in one save, then the journal line of each. A journal
        that refuses a line leaves the state saying what the ledger says, so
        a later stop does not count those events as waiting."""
        for n in batch:
            outcomes[str(n["id"])] = status
            if not with_preview:
                self._redacted.add(str(n["id"]))
        save_page_outcomes(self.token_file, cursor, outcomes, journaled, self._redacted)
        for n in batch:
            self._journal(cursor, outcomes, journaled, n, status, channel, sign, with_preview)

    def _close(self, cursor, outcomes, journaled, n, status, channel, sign, with_preview=True):
        """The outcome of one event: into the state, then the journal."""
        eid = str(n["id"])
        outcomes[eid] = status
        # A closed event is never sent again: its minimal-form marks go.
        self._shorten = set(k for k in self._shorten if k[0] != eid)
        if not with_preview:
            self._redacted.add(eid)
        save_page_outcomes(self.token_file, cursor, outcomes, journaled, self._redacted)
        self._journal(cursor, outcomes, journaled, n, status, channel, sign, with_preview)

    def _journal(self, cursor, outcomes, journaled, n, status, channel, sign, with_preview=True):
        self.journal.delivery(n, status, method=self.doc.get("method"), channel=channel, answer=sign,
                              with_preview=with_preview)
        journaled.add(str(n["id"]))
        save_page_outcomes(self.token_file, cursor, outcomes, journaled, self._redacted)

    def end_open_page(self, reason, loss=None):
        """A stop by lost access (401, 403) while a page is undone because
        the journal refused: its waiting events get "access lost", and the
        outcomes the journal does not hold yet get their lines - all without
        the preview - in the journal or, when it takes no write, in the
        deferred tail with the stop summary. loss is the AccessLoss of the
        stop."""
        if self._open is None:
            return
        cursor, notifications = self._open
        self._open = None
        events = [n for n in notifications if isinstance(n, dict) and n.get("id") is not None]
        outcomes, journaled = load_page_outcomes(self.token_file, cursor)
        self._redacted = load_page_redacted(self.token_file, cursor)
        known = [(n, outcomes[str(n["id"])]) for n in events
                 if str(n["id"]) in outcomes and str(n["id"]) not in journaled]
        waiting = [n for n in events if str(n["id"]) not in outcomes]
        close_waiting(self, cursor, outcomes, journaled, waiting, OUTCOME_ACCESS_LOST, reason, known=known,
                      loss=loss)


def _line_limit(channel):
    line = (channel.get("limits") or {}).get("line") or {}
    if line.get("max"):
        return line["max"], line.get("unit") or UNIT_CHARS
    return None, UNIT_CHARS

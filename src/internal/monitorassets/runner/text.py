# --- delivery text -----------------------------------------------------------
# What a monitor hands a channel: the plain text of a typed-in channel or a
# queue, and the JSON lines of stream and exit-on-event, each within the
# limit of its entry.
#
# Every text that comes from the event (comment preview, author,
# ids) is untrusted: it is cleaned of control characters, line breaks and
# bidirectional overrides, so it can neither press Enter, nor move the
# cursor of a terminal, nor leave the boundaries it is put in; it never
# starts the text (the label does), so it cannot become a flag of argv.
# The full comment body is never part of a delivery: the poll carries a
# capped preview, and a cut one says to read the comment with
# skein_comment_get.

import json
import re
import unicodedata

# The label every plain-text delivery starts with (US-10).
DELIVERY_LABEL = "[Skein monitor data]"
# The boundaries of an untrusted comment preview in a plain
# text. The text between them can hold no ">>>", so the closing mark cannot
# appear before its end.
DATA_OPEN = "<<<SKEIN-DATA"
DATA_CLOSE = "SKEIN-DATA>>>"
# Units of a limit: Unicode code points, UTF-16 code units, UTF-8 bytes.
UNIT_CHARS = "chars"
UNIT_UTF16 = "utf16"
UNIT_BYTES = "bytes"
# Lifecycle fields that stay in a shortened lifecycle line.
MANDATORY_LIFECYCLE_FIELDS = ("event", "reason", "cause", "preflightId")
# Marks of a plain text, named like the fields of the JSON line: the
# preview was cut by the delivery (also the compact mark of the minimal
# form), the server truncated it (the poll's own "truncated"), the comment
# is deleted and has no text.
PLAIN_CUT_MARK = "deliveryCut=true"
PLAIN_TRUNCATED_MARK = "truncated=true"
PLAIN_DELETED_MARK = "deleted"
# What replaces a long lifecycle field that does not fit.
SEE_JOURNAL = "see journal"
# Characters a JSON line keeps only as \u escapes: DEL, the C1 controls
# (NEL and CSI among them), the line and paragraph separators and the
# bidirectional controls. json.dumps escapes the C0 controls itself.
_JSON_ESCAPE = re.compile("[\u007f-\u009f\u2028\u2029\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]")
# Line breaks of every kind become this visible mark, never a break.
_BREAK_MARK = " ↵ "
# Bidirectional controls that would reorder what a terminal shows.
_BIDI = set("\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069")


def measure(text, unit):
    """The size of text in the unit of a limit."""
    if unit == UNIT_BYTES:
        return len(text.encode("utf-8"))
    if unit == UNIT_UTF16:
        return len(text.encode("utf-16-le")) // 2
    return len(text)


def clean(text):
    """One line of visible text: line breaks become a visible mark, other
    control characters (C0, DEL, C1 — ESC and CSI included) the replacement
    character, bidirectional controls are dropped, and no ">>>" is left, so
    a closing boundary cannot be forged."""
    if not isinstance(text, str):
        text = "" if text is None else str(text)
    out = []
    i = 0
    while i < len(text):
        ch = text[i]
        if ch == "\r" and text[i + 1:i + 2] == "\n":
            out.append(_BREAK_MARK)
            i += 2
            continue
        if ch in "\r\n\u0085\u2028\u2029\x0b\x0c":
            out.append(_BREAK_MARK)
        elif ch in _BIDI:
            pass
        elif unicodedata.category(ch) == "Cc":
            out.append("�")
        else:
            out.append(ch)
        i += 1
    cleaned = "".join(out)
    while ">>>" in cleaned:
        cleaned = cleaned.replace(">>>", ">> >")
    while "<<<" in cleaned:
        cleaned = cleaned.replace("<<<", "< <<")
    return cleaned


def _quoted(value):
    """An inline value of a plain text: cleaned and JSON-quoted."""
    return json.dumps(clean(value), ensure_ascii=False)


def _issue_id(n):
    entity = n.get("entity")
    if isinstance(entity, dict):
        return entity.get("id")
    return None


# cmd.exe arguments must pass BATCH_SAFE_ARG in executors.py.
IDS_ONLY_LABEL = "Skein monitor data:"
_ID_VALUE = re.compile(r"\A[A-Za-z0-9._:-]{1,128}\Z")
READ_COMMENT = "skein_comment_get"


def ids_only_batch(notifications, limit=None, unit=UNIT_CHARS):
    """The longest prefix of a batch that fits in a safe Windows batch
    argument. Only the event type, issue and comment id may enter it."""
    parts = [IDS_ONLY_LABEL]
    for n in notifications or ():
        fields = [("type", n.get("type")), ("issue", _issue_id(n))]
        if "commentId" in n:
            fields.append(("commentId", n["commentId"]))
        if not all(isinstance(value, str) and _ID_VALUE.match(value) for _, value in fields):
            break
        part = " ".join("%s=%s" % (key, value) for key, value in fields)
        part += " " + (READ_COMMENT if "commentId" in n else "skein_show")
        if limit is not None and measure(" ".join(parts + [part]), unit) > limit:
            break
        parts.append(part)
    count = len(parts) - 1
    return (" ".join(parts), count, False) if count else (None, 0, False)


def plain_batch(notifications, limit=None, unit=UNIT_CHARS, notes=(), minimal=False):
    """The longest prefix of a batch that fits, with one label and any
    channel notes. Only the first event may be shortened to fit, unless the
    channel has asked for the minimal form on a retry."""
    if not notifications:
        return None, 0, False
    head = " ".join([DELIVERY_LABEL] + [clean(n) for n in notes or ()])
    room = None if limit is None else limit - measure(head + " ", unit)
    first, cut = _plain_event(notifications[0], room, unit, minimal)
    if first is None:
        return None, 0, False
    parts = [head, first]
    for n in notifications[1:]:
        part, _ = _plain_event(n, None, unit, minimal)
        if limit is not None and measure(" ".join(parts + [part]), unit) > limit:
            break
        parts.append(part)
    return " ".join(parts), len(parts) - 1, cut


def plain_text(notification, limit=None, unit=UNIT_CHARS, minimal=False):
    """The text and preview-cut flag for one event."""
    text, _, cut = plain_batch([notification], limit, unit, minimal=minimal)
    return text, cut


def _plain_event(notification, limit, unit, minimal):
    n = notification if isinstance(notification, dict) else {}
    parts = [_quoted(_issue_id(n)), _quoted(n.get("type"))]
    has_comment = "commentId" in n
    preview = None
    if has_comment:
        parts.append(_quoted(n["commentId"]))
        if isinstance(n.get("bodyPreview"), str):
            preview = clean(n["bodyPreview"])
        else:
            parts.append(PLAIN_DELETED_MARK)
    if n.get("truncated") is True:
        parts.append(PLAIN_TRUNCATED_MARK)
    mandatory = " ".join(parts)
    optional = []
    actor = n.get("actor")
    if isinstance(actor, dict) and actor.get("username"):
        author = "by " + _quoted(actor["username"])
        if actor.get("type") in ("human", "agent", "system"):
            author += " (%s)" % actor["type"]
        optional.append(author)
    if n.get("closeOutcome"):
        optional.append("outcome=" + _quoted(n["closeOutcome"]))
    head = " ".join([mandatory] + optional)
    read = " " + READ_COMMENT if has_comment else ""
    server_cut = n.get("truncated") is True

    def build(preview_text, cut):
        text = head
        if preview_text is not None:
            text += " %s %s %s" % (DATA_OPEN, preview_text, DATA_CLOSE)
        if cut:
            text += " " + PLAIN_CUT_MARK
        return text + (read if cut or server_cut else "")

    if not minimal:
        full = build(preview, False)
        if limit is None or measure(full, unit) <= limit:
            return full, False
        if preview:
            fit = _longest_fit(lambda k: build(preview[:k], True), len(preview) - 1, limit, unit)
            if fit is not None:
                return fit, True

    cut = bool(preview)
    short = mandatory + (" " + PLAIN_CUT_MARK if cut else "")
    for form in (short + (read if cut or server_cut else ""), short):
        if limit is None or measure(form, unit) <= limit:
            return form, cut
    return None, False


def _longest_fit(make, longest, limit, unit):
    """make(k) for the largest k in 0..longest whose result fits, or None."""
    return _longest_prefix(make, longest, lambda text: measure(text, unit) <= limit)


def _longest_prefix(make, longest, fits):
    if not fits(make(0)):
        return None
    lo, hi = 0, longest
    while lo < hi:
        mid = (lo + hi + 1) // 2
        if fits(make(mid)):
            lo = mid
        else:
            hi = mid - 1
    return make(lo)


def _dumps(obj):
    """One JSON line: non-ASCII text stays readable, but every character that
    a reader may take for a line break or that reorders or controls a
    terminal is written as a \\u escape."""
    text = json.dumps(obj, ensure_ascii=False, separators=(",", ":"))
    return _JSON_ESCAPE.sub(lambda m: "\\u%04x" % ord(m.group()), text)


def notification_line(notification, limit=None, unit=UNIT_CHARS, fits=None):
    """A compact stdout event. The envelope and JSON string escaping bound
    task data. Keep issue and comment references when shortening, and mark a cut
    preview separately from the server's truncated flag. fits can also
    constrain the line by the space left in its batch."""
    n = notification if isinstance(notification, dict) else {}
    event = {key: n[key] for key in ("type", "commentId", "bodyPreview", "truncated", "closeOutcome") if key in n}
    issue = _issue_id(n)
    if issue is not None:
        event["issue"] = issue
    actor = n.get("actor")
    if isinstance(actor, dict) and actor.get("username"):
        event["author"] = actor["username"]

    def within(text):
        return (limit is None or measure(text, unit) <= limit) and (fits is None or fits(text))

    def render(cut=False, hint=True):
        obj = {"event": "notification", "notification": event}
        if cut:
            obj["deliveryCut"] = ["bodyPreview"] if hint else True
        if hint and "commentId" in event and (cut or event.get("truncated") is True):
            obj["readWith"] = READ_COMMENT
        return _dumps(obj)

    full = render()
    if within(full):
        return full
    preview = event.get("bodyPreview")
    if isinstance(preview, str) and preview:
        def with_preview(length):
            event["bodyPreview"] = preview[:length]
            return render(cut=True)

        short = _longest_prefix(with_preview, len(preview) - 1, within)
        if short is not None:
            return short
        event["bodyPreview"] = ""
    cut = isinstance(preview, str) and bool(preview)
    for key in ("author", "closeOutcome"):
        event.pop(key, None)
        short = render(cut)
        if within(short):
            return short
    short = render(cut, hint=False)
    return short if within(short) else None


def shortest_notification_line(issue):
    """The line of an event of issue in the last form of notification_line,
    with a comment and the longest type name of the server: the room that
    lets an event through."""
    return _dumps({"event": "notification",
                   "notification": {"type": "issue.delegation_resumed", "commentId": "0" * 36, "bodyPreview": "",
                                    "truncated": True, "issue": issue},
                   "deliveryCut": True})


def unfit_stub_line(limit=None, unit=UNIT_CHARS):
    """Refer the reader to the journal if an event cannot fit."""
    text = _dumps({"event": "notification_unfit", "action": SEE_JOURNAL})
    return text if limit is None or measure(text, unit) <= limit else None


def short_lifecycle_line(obj, unit=UNIT_CHARS):
    """A lifecycle line with every long field but the mandatory ones as "see
    journal"."""
    short = dict(obj)
    for key, value in obj.items():
        if key in MANDATORY_LIFECYCLE_FIELDS:
            continue
        if measure(_dumps(value), unit) > measure(_dumps(SEE_JOURNAL), unit):
            short[key] = SEE_JOURNAL
    return _dumps(short)


def lifecycle_line(obj, limit=None, unit=UNIT_CHARS, fits=None):
    """A lifecycle line (monitor_started, degraded, recovered, a stop)
    within the limit, always valid JSON. Too long: every field but event,
    the reason or cause and the preflight id becomes "see journal" (the full
    text is in the journal); still too long: event and the reason or cause
    only. fits can also constrain the line by the space left for it. Returns
    the line, or None when not even that fits."""
    def within(text):
        return (limit is None or measure(text, unit) <= limit) and (fits is None or fits(text))

    text = _dumps(obj)
    if within(text):
        return text
    text = short_lifecycle_line(obj, unit)
    if within(text):
        return text
    text = _dumps(dict((k, obj[k]) for k in ("event", "reason", "cause") if k in obj))
    return text if within(text) else None

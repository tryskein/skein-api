import signal

globals().setdefault("_SKEIN_LOADER_MODE", "legacy")


class _SkeinLoaderSignal(BaseException):
    pass


_skein_loader_stopping = [False]


def _skein_loader_on_signal(signum, frame):
    if not _skein_loader_stopping[0]:
        _skein_loader_stopping[0] = True
        raise _SkeinLoaderSignal()


class _SkeinLoaderStop(Exception):
    def __init__(self, reason, status=None, delete_token=False):
        Exception.__init__(self, reason)
        self.reason, self.status, self.delete_token = reason, status, delete_token
        import time
        self.at = time.time()


_SKEIN_LOADER_STOPS = {
    "token_expired": ("closed", 0),
    "token_file_missing": ("closed", 1),
    "token_file_insecure": ("closed", 1),
    "misconfigured": ("closed", 1),
    "runner_mismatch": ("closed", 1),
    "server_unreachable": ("paused", 1),
    "stopped": ("paused", 0),
    "internal_error": ("paused", 1),
}


def _skein_loader_action(reason, issue, missed_since=None):
    mint = 'skein_get_monitor_script(id="%s")' % issue
    if reason == "token_expired":
        # The same meaning as runner/expiry.py#lost_access_action.
        if missed_since is None:
            check, clocks = "the whole issue %s yourself, the boundary is unknown" % issue, ""
        else:
            check = "issue %s yourself from %s inclusive to now" % (issue, missed_since)
            clocks = ", missedSince is server time"
        return ("The monitor for issue %s has ended: its token expired or was revoked. If you stopped "
                "this monitor yourself and need not follow the issue any more, do nothing. Otherwise, "
                "only if no new monitor runs yet, mint one with %s, repeating subtree and eventTypes if "
                "the earlier mint set them and adding nothing else, and start it, and whether or not one "
                "already runs, check %s. Any token_expiring of this monitor is void, read before or "
                "after this. stoppedAt is the clock of the agent machine%s."
                % (issue, mint, check, clocks))
    if reason == "token_file_missing":
        return ("The monitor for issue %s cannot start: its token file is missing, empty or unreadable. "
                "Mint a new monitor with %s." % (issue, mint))
    if reason == "token_file_insecure":
        return ("The token file of the monitor for issue %s can be read by other users, so the monitor "
                "did not start. Mint a new monitor with %s and run its `prepare` before writing the "
                "token." % (issue, mint))
    if reason == "misconfigured":
        return ("The bootstrap of the monitor for issue %s is broken (the server address, the token "
                "file path or the runner digest is not set). Mint a new monitor with %s." % (issue, mint))
    if reason == "runner_mismatch":
        return ("The runner downloaded for the monitor of issue %s differs from the one this bootstrap "
                "was minted for (the server was updated, or the download was altered), so it was not "
                "run. Mint a new monitor with %s." % (issue, mint))
    if reason == "server_unreachable":
        return ("The monitor for issue %s could not download its runner: the Skein server is "
                "unreachable or refused the download. Run the same bootstrap again later; its token "
                "stays valid until the renewal window runs out." % issue)
    if reason == "stopped":
        return ("The monitor for issue %s was stopped by a signal while starting. Run the same bootstrap "
                "again to resume; its token stays valid until the renewal window runs out." % issue)
    return ("The monitor for issue %s hit an unexpected error. Run the same bootstrap again; if it "
            "happens again, mint a new monitor with %s." % (issue, mint))


def _skein_loader_rm(path, opened=None):
    # Only the opened inode, if given; our state goes too (Windows uid: 0).
    import os
    try:
        if opened is not None:
            cur = os.lstat(path)
            if (cur.st_ino, cur.st_dev) != (opened.st_ino, opened.st_dev):
                return
        os.remove(path)
    except OSError as e:
        # Already gone: still take its state.
        if opened is not None or not isinstance(e, FileNotFoundError):
            return
    d = os.path.dirname(os.path.abspath(path))
    s = os.path.join(d, "state.json")
    try:
        if os.lstat(s).st_uid == getattr(os, "getuid", int)():
            os.remove(s)
    except OSError:
        pass
    try:
        if os.path.basename(d).startswith("skein-mon-"):
            os.rmdir(d)
    except OSError:
        pass


def _skein_loader_boundary(path):
    # The time of the saved poll cursor in UTC; None when our private state
    # holds no RFC 3339 moment with a zone.
    import datetime, json, os, re
    d = os.path.dirname(os.path.abspath(path))
    try:
        fd = os.open(os.path.join(d, "state.json"), os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
        with os.fdopen(fd, "rb") as fh:
            if hasattr(os, "getuid"):
                f, p = os.fstat(fd), os.lstat(d)
                if {f.st_uid, p.st_uid} != {os.getuid()} or f.st_mode & 0o077 or p.st_mode & 0o022:
                    return None
            doc = json.loads(fh.read().decode("utf-8"))
        if doc["version"] != 1 or type(doc["cursor"]["id"]) is not int:
            return None
        m = re.match(r"([0-9]{4}-[0-9]{2}-[0-9]{2})[Tt]([0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.[0-9]+)?"
                     r"(?:[Zz]|([+-])([01][0-9]|2[0-3]):([0-5][0-9]))\Z", doc["cursor"]["ts"])
        at = datetime.datetime.strptime(m.group(1) + m.group(2), "%Y-%m-%d%H:%M:%S")
        if m.group(3):
            zone = datetime.timedelta(hours=int(m.group(4)), minutes=int(m.group(5)))
            at = at - zone if m.group(3) == "+" else at + zone
        return at.isoformat() + "Z"
    except (OSError, ValueError, OverflowError, KeyError, TypeError, AttributeError):
        return None


def _skein_loader_finish(stop):
    _skein_loader_stopping[0] = True
    import json, os, sys, time
    path = os.environ.get("SKEIN_TOKEN_FILE", "")
    # The boundary, before the state goes with the token.
    since = _skein_loader_boundary(path) if stop.reason == "token_expired" else None
    if stop.delete_token and path:
        _skein_loader_rm(path)
    event, code = _SKEIN_LOADER_STOPS[stop.reason]
    line = {"event": event, "reason": stop.reason,
            "action": _skein_loader_action(stop.reason, os.environ.get("SKEIN_ISSUE", ""), since)}
    if stop.status is not None:
        line["status"] = stop.status
    if stop.reason == "token_expired":
        line["stoppedAt"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(stop.at))
        if since is not None:
            line["missedSince"] = since
    sys.stdout.write(json.dumps(line, separators=(",", ":")) + "\n")
    sys.stdout.flush()
    sys.exit(code)


def _skein_loader_fetch():
    import hashlib, http.client, os, stat, urllib.error, urllib.request as u
    path = os.environ.get("SKEIN_TOKEN_FILE", "")
    base = os.environ.get("SKEIN_PUBLIC_URL", "")
    want = os.environ.get("SKEIN_RUNNER_SHA256", "")
    if not path or not base or not want:
        raise _SkeinLoaderStop("misconfigured", delete_token=bool(path))
    try:
        fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
    except FileNotFoundError:
        raise _SkeinLoaderStop("token_file_missing", delete_token=True)
    except OSError:
        raise _SkeinLoaderStop("token_file_missing")
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise _SkeinLoaderStop("token_file_missing")
        # Private: ours, and 0600 or in our 0700 dir (made by prepare).
        if hasattr(os, "getuid"):
            uid = os.getuid()
            private = st.st_uid == uid and not st.st_mode & 0o077
            if st.st_uid == uid and not private:
                try:
                    d = os.lstat(os.path.dirname(os.path.abspath(path)))
                    private = stat.S_ISDIR(d.st_mode) and d.st_uid == uid and not d.st_mode & 0o077
                except OSError:
                    pass
            if not private:
                # The token is burnt: do not leave our readable copy behind.
                if st.st_uid == uid:
                    _skein_loader_rm(path, st)
                raise _SkeinLoaderStop("token_file_insecure")
        token = os.read(fd, 65536).decode("utf-8").strip()
    except (OSError, UnicodeDecodeError):
        raise _SkeinLoaderStop("token_file_missing")
    finally:
        os.close(fd)
    if not token:
        raise _SkeinLoaderStop("token_file_missing", delete_token=True)
    req = u.Request(base + "/agent/v1/monitor-script",
                    headers={"X-Skein-Api-Key": token, "User-Agent": "skein-monitor/1"})

    class NoRedirect(u.HTTPRedirectHandler):
        # A redirect would leak the token and run foreign code.
        def redirect_request(self, *args):
            return None
    try:
        with u.build_opener(NoRedirect).open(req, timeout=30) as resp:
            if resp.getcode() != 200:
                raise _SkeinLoaderStop("server_unreachable")
            body = resp.read()
    except urllib.error.HTTPError as exc:
        if exc.code == 401:
            raise _SkeinLoaderStop("token_expired", status=401, delete_token=True)
        raise _SkeinLoaderStop("server_unreachable")
    except (urllib.error.URLError, http.client.HTTPException, OSError):
        raise _SkeinLoaderStop("server_unreachable")
    # Only the exact runner the mint named is executed.
    if hashlib.sha256(body).hexdigest() != want:
        raise _SkeinLoaderStop("runner_mismatch", delete_token=True)
    return body.decode("utf-8")


# The handlers are installed INSIDE the try: a signal at any later point
# (imports, download, the runner's start-up before its own handlers) ends in
# exactly one "stopped" line (US-3, INV-3); after exec the runner leaves
# through SystemExit. The handler raises at most once and every inner handler
# sets the stopping flag first, so the outer try catches only a signal at the
# very start of one of them.
_skein_loader_outcome = None
try:
    try:
        signal.signal(signal.SIGTERM, _skein_loader_on_signal)
        signal.signal(signal.SIGINT, _skein_loader_on_signal)
        if _SKEIN_LOADER_MODE == "client":
            # The client branch (monitorassets/loader_client), carried as the
            # source _skein_loader_client_src; it never returns. Without
            # `client` none of it runs.
            exec(compile(_skein_loader_client_src, "<skein-loader-client>", "exec"), globals())
            loader_client_main()
        _skein_loader_body = _skein_loader_fetch()
        exec(_skein_loader_body)
    except SystemExit:
        raise
    except _SkeinLoaderStop as _skein_loader_exc:
        _skein_loader_stopping[0] = True
        _skein_loader_outcome = _skein_loader_exc
    except _SkeinLoaderSignal:
        _skein_loader_outcome = _SkeinLoaderStop("stopped")
    except Exception:
        _skein_loader_stopping[0] = True
        import sys, traceback
        sys.stderr.write(traceback.format_exc())
        _skein_loader_outcome = _SkeinLoaderStop("internal_error")
    except BaseException:
        # A signal exception that is not ours: the runner's StopSignal
        # escaping its start-up before it could print anything.
        _skein_loader_stopping[0] = True
        _skein_loader_outcome = _SkeinLoaderStop("stopped")
except SystemExit:
    raise
except BaseException:
    _skein_loader_stopping[0] = True
    _skein_loader_outcome = _SkeinLoaderStop("stopped")
_skein_loader_finish(_skein_loader_outcome)

#!/usr/bin/env python3
"""Regression scenario of the client branch of the loader: a 403 an edge in
front of Skein answers the runner download with, an HTML page, is
server_unreachable, not the loss of visibility.

The starter.py of a call with `client` runs the served loader in a
subprocess against a test server whose runner route answers with that 403.
The loader ends with one paused server_unreachable line and leaves the
token directory as it was: the token, the state with its kept rest. A
loader that takes the 403 for the loss of visibility ends the monitor and
deletes the token instead, and the test fails on it.

The file stands alone on purpose: it uses only the standard library and the
harness interfaces LoaderServer (send_body), served_loader, starter and
subprocess_runner, and keeps its own helpers (the token directory, the run
of the loader, the snapshot of its files), so it can be laid over an
earlier tree of the loader.

Run on its own: python3 internal/handler/assets/runner_tests/edge403_loader_regression_test.py
"""

import hashlib
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from harness import LoaderServer, served_loader, starter, subprocess_runner  # noqa: E402

ISSUE = "zz-52"
TOKEN = "skm_" + "e" * 43
# The page an edge answers its 403 with.
EDGE_HTML = b"<html><body><h1>403 Forbidden</h1></body></html>"
# A state that keeps a rest, as a monitor stopped mid-batch leaves it.
STATE = {"version": 1, "cursor": {"ts": "2026-01-01T00:00:00Z", "id": 7},
         "remainder": {"events": [{"id": 8, "type": "comment_added", "entity": {"type": "issue", "id": ISSUE},
                                   "commentId": "c-8"}],
                       "next": {"ts": "2026-01-01T00:00:01Z", "id": 9}, "rootClosed": False}}
# How long the run of the loader may take before the test fails.
GUARD_SEC = 90


def token_dir(test):
    """A private token directory as prepare and a monitor leave it: the
    token, starter.py of a call with client and the state; returns (root,
    the directory)."""
    root = tempfile.mkdtemp(prefix="skein-edge403-loader-")
    test.addCleanup(shutil.rmtree, root, True)
    os.mkdir(os.path.join(root, "state"), 0o700)
    directory = os.path.join(root, "skein-mon-zz-52-0123456789abcdef")
    os.mkdir(directory, 0o700)
    files = {"token": TOKEN.encode(), "starter.py": starter(client=True).encode("ascii"),
             "exclude_session": b"mcp-session-52\n", "state.json": json.dumps(STATE).encode()}
    for name, data in files.items():
        path = os.path.join(directory, name)
        with open(path, "wb") as fh:
            fh.write(data)
        os.chmod(path, 0o600)
    return root, directory


def snapshot(directory):
    """Every file of the directory with its bytes and mode; None when it is
    gone."""
    if not os.path.isdir(directory):
        return None
    out = {}
    for name in sorted(os.listdir(directory)):
        path = os.path.join(directory, name)
        with open(path, "rb") as fh:
            out[name] = (fh.read(), stat.S_IMODE(os.lstat(path).st_mode))
    return out


def run_working_command(root, directory, url):
    """The working command of the monitor once: starter.py, which downloads
    and runs the served loader; returns (exit code, stdout lines, stderr)."""
    env = dict((k, v) for k, v in os.environ.items() if not k.startswith("SKEIN_"))
    env.update({"SKEIN_MONITOR_MODE": "run", "SKEIN_MONITOR_PREFLIGHT": "1", "SKEIN_MONITOR_CHANNEL": "",
                "SKEIN_MONITOR_BLIND": "", "SKEIN_PUBLIC_URL": url, "SKEIN_ISSUE": ISSUE,
                "SKEIN_TOKEN_FILE": os.path.join(directory, "token"),
                "SKEIN_EXCLUDE_SESSION": "mcp-session-52", "SKEIN_RUNNER_SHA256": "ab" * 32,
                "SKEIN_LOADER_SHA256": hashlib.sha256(served_loader().encode("utf-8")).hexdigest(),
                "SKEIN_CLIENT": "alpha", "SKEIN_PLATFORM": "posix",
                "XDG_STATE_HOME": os.path.join(root, "state")})
    proc = subprocess.run([sys.executable, os.path.join(directory, "starter.py")], stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, env=env, universal_newlines=True, timeout=GUARD_SEC)
    lines = []
    for raw in proc.stdout.splitlines():
        if raw.strip():
            try:
                lines.append(json.loads(raw))
            except ValueError:
                raise AssertionError("a stdout line is not JSON: %r" % raw)
    return proc.returncode, lines, proc.stderr


@unittest.skipUnless(os.name == "posix", "the POSIX client loader")
@subprocess_runner
class EdgeForbiddenLoaderTest(unittest.TestCase):

    def test_an_edge_403_of_the_runner_download_is_server_unreachable(self):
        srv = LoaderServer(lambda h: h.send_body(403, EDGE_HTML))
        self.addCleanup(srv.stop)
        root, directory = token_dir(self)
        before = snapshot(directory)
        rc, lines, err = run_working_command(root, directory, srv.url())
        self.assertEqual(srv.script_hits, 1, err)
        self.assertEqual([(l.get("event"), l.get("reason")) for l in lines], [("paused", "server_unreachable")],
                         err)
        self.assertEqual(rc, 1, err)
        self.assertEqual(snapshot(directory), before, "the token directory changed")


if __name__ == "__main__":
    unittest.main()

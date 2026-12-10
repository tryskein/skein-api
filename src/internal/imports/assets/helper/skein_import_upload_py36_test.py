#!/usr/bin/env python3
"""The upload helper of the import (skein-import-upload.py) against a fake
Skein listener and a fake storage on loopback: matrix row 92.

The token is read from its file and goes only in the X-Skein-Import-Token
header of the descriptor request: not in a URL or query, not in the child's
argv, not in the output, never to storage (not even through a redirect). The
form is posted to storage without it. One line is printed. A lost answer of
the descriptor or of storage is repeated and the upload goes through; a
refusal of storage is a short code.

Every scenario runs twice: in this process (main() of the helper loaded under
the module name of its file, so a mutation tool keyed by module finds it) and
as a child interpreter, the way an agent runs it; the child runs are skipped
under mutmut, which does not measure a child.

Run on its own: python3 internal/imports/assets/helper/skein_import_upload_py36_test.py
Standard library of Python 3.6 only (progon kinds pyunit and pyunit36).
"""

import contextlib
import io
import json
import os
import shutil
import socketserver
import subprocess
import sys
import tempfile
import threading
import types
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse

HERE = os.path.dirname(os.path.abspath(__file__))
HELPER = os.path.join(HERE, "skein-import-upload.py")
# The module mutmut derives from the file's path relative to src.
HELPER_MODULE = "internal.imports.assets.helper.skein-import-upload"
UNDER_MUTMUT = "MUTANT_UNDER_TEST" in os.environ

TOKEN = "sku_" + "Tk9-" * 10 + "z_Q"
TOKEN_HEADER = "X-Skein-Import-Token"
DESCRIPTOR_PATH = "/agent/v1/import-upload"
STORAGE_PATH = "/import-bucket"
FIELDS = {"key": "imports/uploads/0001", "policy": "c2lnbmVk", "Content-Type": "application/json"}
MANIFEST = json.dumps({"schema": "skein-import/v1", "importId": "row-92", "items": []}).encode("utf-8")
PROXY_VARS = ("http_proxy", "https_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY")


def load_helper():
    """The helper as a module named HELPER_MODULE (main() does not run)."""
    mod = types.ModuleType(HELPER_MODULE)
    mod.__file__ = HELPER
    with open(HELPER, "r") as fh:
        code = compile(fh.read(), HELPER, "exec")
    exec(code, mod.__dict__)
    return mod


class ThreadingHTTPServer(socketserver.ThreadingMixIn, HTTPServer):
    """http.server.ThreadingHTTPServer of Python 3.7, for Python 3.6."""

    daemon_threads = True


class Seen(object):
    """One request a fake server received."""

    def __init__(self, method, path, headers, body):
        self.method = method
        self.path = path
        self.headers = headers
        self.body = body

    def text(self):
        """Everything of the request as one text."""
        lines = ["%s %s" % (self.method, self.path)]
        lines.extend("%s: %s" % kv for kv in self.headers)
        return "\n".join(lines) + "\n" + self.body.decode("latin-1")


class Fake(object):
    """A fake HTTP server on loopback. answers is a list of what to do with
    each request in turn, the last repeated: "drop" closes the connection
    without an answer; ("broken", status) sends the status and headers
    that promise a longer body than it sends, then closes the connection;
    otherwise a callable (fake, request) -> (status, headers, body)."""

    def __init__(self, answers):
        self.answers = list(answers)
        self.seen = []
        self.on_request = None
        self.lock = threading.Lock()
        fake = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def handle_any(self):
                n = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(n) if n else b""
                req = Seen(self.command, self.path, list(self.headers.items()), body)
                with fake.lock:
                    fake.seen.append(req)
                    answer = fake.answers[0] if len(fake.answers) == 1 else fake.answers.pop(0)
                if fake.on_request:
                    fake.on_request(req)
                if answer == "drop":
                    self.close_connection = True
                    return
                if isinstance(answer, tuple) and answer[0] == "broken":
                    self.send_response(answer[1])
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", "1000")
                    self.end_headers()
                    self.wfile.write(b'{"error":"database_')
                    self.wfile.flush()
                    self.close_connection = True
                    return
                status, headers, out = answer(fake, req)
                self.send_response(status)
                for k, v in headers:
                    self.send_header(k, v)
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

            do_GET = handle_any
            do_POST = handle_any

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever)
        self.thread.daemon = True
        self.thread.start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


def form(storage):
    """The descriptor answer that points at storage."""
    body = json.dumps({"url": storage.base + STORAGE_PATH, "fields": FIELDS,
                       "expiresAt": "2030-01-01T00:00:00Z"}).encode("utf-8")
    return lambda fake, req: (200, [("Content-Type", "application/json"), ("Cache-Control", "no-store")], body)


def stored(fake, req):
    return 204, [], b""


def refused(status, body):
    return lambda fake, req: (status, [("Content-Type", "application/json")], body)


class HelperContract(object):
    """The scenarios; a subclass says how the helper runs (invoke())."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="skein-import-helper-")
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.token_file = os.path.join(self.tmp, "token")
        with open(self.token_file, "w") as fh:
            fh.write(TOKEN + "\n")
        self.manifest = os.path.join(self.tmp, "tree.json")
        with open(self.manifest, "wb") as fh:
            fh.write(MANIFEST)
        self.fakes = []

    def tearDown(self):
        for fake in self.fakes:
            fake.close()

    def fake(self, answers):
        f = Fake(answers)
        self.fakes.append(f)
        return f

    def upload(self, listener):
        return self.invoke([listener.base + DESCRIPTOR_PATH, self.token_file, self.manifest])

    def assert_one_line(self, out, want):
        self.assertEqual(out, want + "\n")
        self.assertNotIn(TOKEN, out)

    def assert_token_only_in_header(self, listener, storage):
        for req in listener.seen:
            self.assertEqual(req.method, "GET")
            self.assertEqual(req.path, DESCRIPTOR_PATH, "the token or anything else is in the URL")
            self.assertEqual(urlparse(req.path).query, "")
            self.assertEqual([v for k, v in req.headers if k.lower() == TOKEN_HEADER.lower()], [TOKEN])
            others = [(k, v) for k, v in req.headers if k.lower() != TOKEN_HEADER.lower()]
            self.assertNotIn(TOKEN, repr(others))
            self.assertEqual(req.body, b"")
        for req in storage.seen:
            self.assertNotIn(TOKEN, req.text(), "the token reached storage")

    def test_token_goes_only_in_the_header_and_the_form_is_posted_without_it(self):
        storage = self.fake([stored])
        listener = self.fake([form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 0, out)
        self.assert_one_line(out, "uploaded %d bytes" % len(MANIFEST))
        self.assertEqual(len(listener.seen), 1)
        self.assertEqual(len(storage.seen), 1)
        self.assert_token_only_in_header(listener, storage)
        post = storage.seen[0]
        self.assertEqual(post.method, "POST")
        self.assertEqual(post.path, STORAGE_PATH)
        ctype = dict((k.lower(), v) for k, v in post.headers)["content-type"]
        self.assertTrue(ctype.startswith("multipart/form-data; boundary="), ctype)
        boundary = ctype.split("boundary=", 1)[1].encode("ascii")
        parts = post.body.split(b"--" + boundary)
        self.assertEqual(parts[-1], b"--\r\n")
        named = {}
        for part in parts[1:-1]:
            head, _, value = part.partition(b"\r\n\r\n")
            name = head.split(b'name="', 1)[1].split(b'"', 1)[0].decode("utf-8")
            named[name] = value[:-2]
        self.assertEqual(sorted(named), sorted(list(FIELDS) + ["file"]))
        for k, v in FIELDS.items():
            self.assertEqual(named[k], v.encode("utf-8"))
        self.assertEqual(named["file"], MANIFEST)
        self.assertLess(post.body.index(b'name="policy"'), post.body.index(b'name="file"'),
                        "storage reads the fields before the file")

    def test_a_redirect_of_the_descriptor_does_not_carry_the_token(self):
        storage = self.fake([stored])
        storage.answers = [lambda fake, req: form(fake)(fake, req) if req.method == "GET" else stored(fake, req)]
        listener = self.fake([lambda fake, req: (302, [("Location", storage.base + DESCRIPTOR_PATH)], b"")])
        code, out = self.upload(listener)
        self.assertEqual(code, 0, out)
        self.assert_one_line(out, "uploaded %d bytes" % len(MANIFEST))
        self.assertEqual([r.method for r in storage.seen], ["GET", "POST"])
        self.assert_token_only_in_header(listener, storage)

    def test_lost_answers_of_the_descriptor_and_storage_are_repeated(self):
        storage = self.fake(["drop", stored])
        listener = self.fake(["drop", form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 0, out)
        self.assert_one_line(out, "uploaded %d bytes" % len(MANIFEST))
        self.assertEqual(len(listener.seen), 2)
        self.assertEqual(len(storage.seen), 2)
        self.assertEqual(storage.seen[0].body, storage.seen[1].body)
        self.assert_token_only_in_header(listener, storage)

    def test_a_temporary_failure_of_storage_is_repeated(self):
        storage = self.fake([refused(503, b"<Error><Code>SlowDown</Code></Error>"), stored])
        listener = self.fake([form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 0, out)
        self.assertEqual(len(storage.seen), 2)

    def test_429_and_500_are_temporary(self):
        storage = self.fake([refused(429, b""), refused(500, b""), stored])
        listener = self.fake([form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 0, out)
        self.assert_one_line(out, "uploaded %d bytes" % len(MANIFEST))
        self.assertEqual(len(storage.seen), 3)

    def test_a_refusal_of_storage_is_a_short_code(self):
        storage = self.fake([refused(403, b"<?xml version=\"1.0\"?><Error><Code>AccessDenied</Code>"
                                          b"<Message>Policy expired " + b"x" * 4000 + b"</Message></Error>")])
        listener = self.fake([form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 1)
        self.assert_one_line(out, "error: storage_refused 403 AccessDenied")
        self.assertEqual(len(storage.seen), 1, "a refusal is not repeated")
        self.assert_token_only_in_header(listener, storage)

    def test_a_refusal_of_storage_without_a_readable_code_is_a_short_code(self):
        for body, want in ((b"Forbidden", "error: storage_refused 403"),
                           (b"\xff\xfe<Code>AccessDenied</Code>", "error: storage_refused 403 AccessDenied")):
            storage = self.fake([refused(403, body)])
            code, out = self.upload(self.fake([form(storage)]))
            self.assertEqual((code, out), (1, want + "\n"), body)

    def test_storage_answers_200_to_299_are_success(self):
        for status, want in ((200, "uploaded %d bytes" % len(MANIFEST)), (299, "uploaded %d bytes" % len(MANIFEST)),
                             (300, "error: storage_refused 300")):
            storage = self.fake([refused(status, b"")])
            code, out = self.upload(self.fake([form(storage)]))
            self.assertEqual(out, want + "\n", status)
            self.assertEqual(len(storage.seen), 1, status)

    def test_storage_that_never_answers_is_a_short_code(self):
        storage = self.fake(["drop"])
        listener = self.fake([form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 1)
        self.assert_one_line(out, "error: storage_unreachable")
        self.assertEqual(len(storage.seen), 3)

    def test_a_temporary_answer_whose_body_breaks_is_repeated(self):
        storage = self.fake([stored])
        listener = self.fake([("broken", 503), form(storage)])
        code, out = self.upload(listener)
        self.assertEqual(code, 0, out)
        self.assert_one_line(out, "uploaded %d bytes" % len(MANIFEST))
        self.assertEqual(len(listener.seen), 2)

    def test_temporary_answers_whose_body_breaks_end_in_a_short_code(self):
        listener = self.fake([("broken", 503)])
        code, out = self.upload(listener)
        self.assertEqual(code, 1)
        self.assert_one_line(out, "error: descriptor_refused 503")
        self.assertEqual(len(listener.seen), 3)

    def test_a_refusal_of_the_descriptor_is_its_code(self):
        listener = self.fake([refused(422, b'{"error":"upload_not_found","message":"no such upload"}')])
        code, out = self.upload(listener)
        self.assertEqual(code, 1)
        self.assert_one_line(out, "error: upload_not_found 422")
        self.assertEqual(len(listener.seen), 1)

    def test_a_refusal_of_the_descriptor_without_a_code_is_a_short_code(self):
        for body in (b"[]", b'"upload_not_found"', b'{"message": "no code"}', b'{"error": 5}',
                     b'{"error": "Not A Code"}'):
            listener = self.fake([refused(422, body)])
            code, out = self.upload(listener)
            self.assertEqual((code, out), (1, "error: descriptor_refused 422\n"), body)

    def test_a_descriptor_that_never_answers_is_a_short_code(self):
        listener = self.fake(["drop"])
        code, out = self.upload(listener)
        self.assertEqual(code, 1)
        self.assert_one_line(out, "error: descriptor_unreachable")
        self.assertEqual(len(listener.seen), 3)

    def test_a_broken_descriptor_is_a_short_code(self):
        for body in (b"not json", b'{"url": 1, "fields": {}}', b'{"url": "ftp://x/y", "fields": {}}',
                     b'{"url": "http://127.0.0.1:9/", "fields": {"a": 1}}', b'{"fields": {}}', b"[]"):
            listener = self.fake([lambda fake, req, body=body: (200, [], body)])
            code, out = self.upload(listener)
            self.assertEqual((code, out), (1, "error: descriptor_invalid\n"), body)

    def test_a_bad_token_file_sends_nothing(self):
        listener = self.fake([form(self.fake([stored]))])
        for name, content in (("short", "sku_abc"), ("api key", "ska_" + "A" * 43), ("binary", "sku_\xff"),
                              ("large", TOKEN + " " * 5000),
                              ("one byte over the limit", TOKEN + " " * (4097 - len(TOKEN)))):
            with open(self.token_file, "w", encoding="latin-1") as fh:
                fh.write(content)
            code, out = self.upload(listener)
            self.assertEqual((code, out), (1, "error: token_invalid\n"), name)
        os.remove(self.token_file)
        code, out = self.upload(listener)
        self.assertEqual((code, out), (1, "error: token_file_unreadable\n"))
        self.assertEqual(listener.seen, [])

    def test_a_token_file_at_the_limit_is_read(self):
        with open(self.token_file, "w") as fh:
            fh.write(TOKEN + " " * (4096 - len(TOKEN)))
        code, out = self.upload(self.fake([form(self.fake([stored]))]))
        self.assertEqual(code, 0, out)
        self.assert_one_line(out, "uploaded %d bytes" % len(MANIFEST))

    def test_an_https_storage_url_is_posted_to(self):
        closed = self.fake([stored])
        closed.close()
        self.fakes.remove(closed)
        body = json.dumps({"url": closed.base.replace("http://", "https://") + STORAGE_PATH,
                           "fields": FIELDS}).encode("utf-8")
        listener = self.fake([lambda fake, req: (200, [], body)])
        code, out = self.upload(listener)
        self.assertEqual((code, out), (1, "error: storage_unreachable\n"))

    def test_an_unreadable_manifest_sends_nothing(self):
        listener = self.fake([form(self.fake([stored]))])
        os.remove(self.manifest)
        code, out = self.upload(listener)
        self.assertEqual((code, out), (1, "error: file_unreadable\n"))
        self.assertEqual(listener.seen, [])

    def test_a_wrong_command_line_prints_the_usage(self):
        for argv in ([], ["http://127.0.0.1:9/x", self.token_file],
                     ["not-a-url", self.token_file, self.manifest],
                     ["http://127.0.0.1:9/x", self.token_file, self.manifest, "extra"]):
            code, out = self.invoke(argv)
            self.assertEqual(code, 2, argv)
            self.assertEqual(out, "usage: skein-import-upload.py DESCRIPTOR_URL TOKEN_FILE MANIFEST_FILE\n")


class InProcess(HelperContract, unittest.TestCase):
    """main() of the helper in this process, without the pauses between
    repeats."""

    def setUp(self):
        HelperContract.setUp(self)
        saved = dict((k, os.environ.pop(k)) for k in PROXY_VARS if k in os.environ)
        self.addCleanup(os.environ.update, saved)
        self.helper = load_helper()
        self.helper.RETRY_PAUSES = (0.0, 0.0)

    def invoke(self, argv):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            code = self.helper.main(["skein-import-upload.py"] + list(argv))
        return code, out.getvalue()

    def test_the_pauses_between_repeats_grow_in_order(self):
        slept = []
        self.helper.time = types.SimpleNamespace(sleep=slept.append)
        self.helper.RETRY_PAUSES = (1.0, 2.0)
        storage = self.fake(["drop", "drop", stored])
        code, out = self.upload(self.fake([form(storage)]))
        self.assertEqual(code, 0, out)
        self.assertEqual(slept, [1.0, 2.0])

    def test_every_request_has_the_timeout(self):
        real, timeouts = self.helper.urlopen, []

        def recording(req, *args, **kwargs):
            timeouts.append(kwargs.get("timeout"))
            return real(req, *args, **kwargs)

        self.helper.urlopen = recording
        code, out = self.upload(self.fake([form(self.fake([stored]))]))
        self.assertEqual(code, 0, out)
        self.assertEqual(timeouts, [self.helper.TIMEOUT_SECONDS] * 2)


@unittest.skipIf(UNDER_MUTMUT, "runs the helper in a child interpreter, which mutmut does not measure")
class ChildProcess(HelperContract, unittest.TestCase):
    """The helper as an agent runs it: python3 FILE ARGS, a child process.
    Its argv is read from /proc while the descriptor request is served."""

    def invoke(self, argv):
        env = dict((k, v) for k, v in os.environ.items() if k not in PROXY_VARS)
        child = []
        cmdlines = []

        def read_argv(req):
            path = "/proc/%d/cmdline" % child[0].pid
            if os.path.exists(path):
                with open(path, "rb") as fh:
                    cmdlines.append(fh.read())

        for fake in self.fakes:
            fake.on_request = read_argv
        proc = subprocess.Popen([sys.executable, HELPER] + list(argv), stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, env=env)
        child.append(proc)
        out, err = proc.communicate(timeout=60)
        out, err = out.decode("utf-8"), err.decode("utf-8")
        self.assertEqual(err, "", "the helper writes nothing to stderr")
        self.assertNotIn(TOKEN.encode("ascii"), b"".join(cmdlines), "the token is in the child's argv")
        self.assertNotIn(TOKEN, " ".join(argv))
        if os.path.exists("/proc/self/cmdline") and any(f.seen for f in self.fakes):
            self.assertTrue(cmdlines, "the argv of the child was not read")
        return proc.returncode, out


if __name__ == "__main__":
    unittest.main()

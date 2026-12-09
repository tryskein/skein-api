#!/usr/bin/env python3
"""Upload a Skein import manifest to storage.

Usage:

    python3 skein-import-upload.py DESCRIPTOR_URL TOKEN_FILE MANIFEST_FILE

DESCRIPTOR_URL is the descriptorUrl the upload permission of skein_import
returned, TOKEN_FILE a file that holds its token, MANIFEST_FILE the manifest.
The script reads the token from the file and sends it only in the
X-Skein-Import-Token header of the descriptor request: never in a URL, an
argument or its output, and never to storage. It gets the signed form from
the descriptor and posts the file with it straight to storage.

It prints one line: "uploaded N bytes" and exits 0, or "error: CODE ..." and
exits 1 (2 for a wrong command line). A request whose answer is lost, or
that storage or the server answers with a temporary failure, is repeated a
few times; the form may be posted again until it expires.

Python 3.6 or later, standard library only.
"""

import json
import re
import sys
import time
import uuid
from http.client import HTTPException
from urllib.error import HTTPError, URLError
from urllib.parse import urlparse
from urllib.request import Request, urlopen

HELPER_VERSION = "1"
TOKEN_HEADER = "X-Skein-Import-Token"
TIMEOUT_SECONDS = 60
ATTEMPTS = 3
RETRY_PAUSES = (1.0, 2.0)
MAX_TOKEN_FILE_BYTES = 4096
TOKEN_RE = re.compile(r"^sku_[A-Za-z0-9_-]{43}$")
STORAGE_CODE_RE = re.compile(r"<Code>([A-Za-z]{1,64})</Code>")
SKEIN_CODE_RE = re.compile(r"^[a-z][a-z0-9_]{0,63}$")


class Failure(Exception):
    """A failure with the short code the script prints."""

    def __init__(self, code, detail=""):
        Exception.__init__(self, code)
        self.code = code
        self.detail = detail

    def line(self):
        if self.detail:
            return "error: %s %s" % (self.code, self.detail)
        return "error: %s" % self.code


def http_url(value):
    parsed = urlparse(value)
    return parsed.scheme in ("http", "https") and bool(parsed.netloc)


def read_token(path):
    try:
        with open(path, "rb") as f:
            raw = f.read(MAX_TOKEN_FILE_BYTES + 1)
    except (IOError, OSError):
        raise Failure("token_file_unreadable")
    try:
        token = raw.decode("ascii").strip()
    except UnicodeDecodeError:
        raise Failure("token_invalid")
    if len(raw) > MAX_TOKEN_FILE_BYTES or not TOKEN_RE.match(token):
        raise Failure("token_invalid")
    return token


def read_manifest(path):
    try:
        with open(path, "rb") as f:
            return f.read()
    except (IOError, OSError):
        raise Failure("file_unreadable")


def transient_status(status):
    return status == 429 or status >= 500


def send(make_request, lost_code):
    """Send the request make_request builds, repeating it when the answer is
    lost or temporary. Returns (status, body) of the last answer."""
    status, body = None, b""
    for attempt in range(ATTEMPTS):
        if attempt:
            time.sleep(RETRY_PAUSES[min(attempt - 1, len(RETRY_PAUSES) - 1)])
        try:
            with urlopen(make_request(), timeout=TIMEOUT_SECONDS) as resp:
                return resp.status, resp.read()
        except HTTPError as e:
            status = e.code
            try:
                body = e.read()
            except (OSError, HTTPException, ValueError):
                # The body broke or stalled after the status line: the
                # status stands, the body is lost.
                body = b""
            if not transient_status(status):
                return status, body
        except (URLError, OSError, HTTPException, ValueError):
            status, body = None, b""
    if status is None:
        raise Failure(lost_code)
    return status, body


def skein_code(body):
    try:
        doc = json.loads(body.decode("utf-8"))
    except (ValueError, UnicodeDecodeError):
        return ""
    code = doc.get("error") if isinstance(doc, dict) else None
    if isinstance(code, str) and SKEIN_CODE_RE.match(code):
        return code
    return ""


def fetch_form(descriptor_url, token):
    def build():
        req = Request(descriptor_url, method="GET")
        # Not sent again if the server redirects.
        req.add_unredirected_header(TOKEN_HEADER, token)
        req.add_header("Accept", "application/json")
        req.add_header("User-Agent", "skein-import-upload/" + HELPER_VERSION)
        return req

    status, body = send(build, "descriptor_unreachable")
    if status != 200:
        raise Failure(skein_code(body) or "descriptor_refused", str(status))
    try:
        doc = json.loads(body.decode("utf-8"))
        url, fields = doc["url"], doc["fields"]
    except (ValueError, UnicodeDecodeError, KeyError, TypeError):
        raise Failure("descriptor_invalid")
    if not isinstance(url, str) or not http_url(url) or not isinstance(fields, dict) or \
            not all(isinstance(k, str) and isinstance(v, str) for k, v in fields.items()):
        raise Failure("descriptor_invalid")
    return url, fields


def form_body(fields, filename, content):
    boundary = "skein-import-" + uuid.uuid4().hex
    parts = []
    for name in sorted(fields):
        parts.append(("--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n"
                      % (boundary, name, fields[name])).encode("utf-8"))
    parts.append(("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n"
                  "Content-Type: application/json\r\n\r\n" % (boundary, filename)).encode("utf-8"))
    parts.append(content)
    parts.append(("\r\n--%s--\r\n" % boundary).encode("utf-8"))
    return b"".join(parts), "multipart/form-data; boundary=" + boundary


def post_form(url, fields, content):
    body, content_type = form_body(fields, "manifest.json", content)

    def build():
        req = Request(url, data=body, method="POST")
        req.add_header("Content-Type", content_type)
        req.add_header("User-Agent", "skein-import-upload/" + HELPER_VERSION)
        return req

    status, answer = send(build, "storage_unreachable")
    if status < 200 or status >= 300:
        m = STORAGE_CODE_RE.search(answer.decode("utf-8", "replace"))
        detail = str(status) + (" " + m.group(1) if m else "")
        raise Failure("storage_refused", detail)


def main(argv):
    if len(argv) != 4 or not http_url(argv[1]):
        print("usage: skein-import-upload.py DESCRIPTOR_URL TOKEN_FILE MANIFEST_FILE")
        return 2
    try:
        token = read_token(argv[2])
        content = read_manifest(argv[3])
        url, fields = fetch_form(argv[1], token)
        post_form(url, fields, content)
    except Failure as f:
        print(f.line())
        return 1
    print("uploaded %d bytes" % len(content))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

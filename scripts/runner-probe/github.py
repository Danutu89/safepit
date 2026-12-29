#!/usr/bin/env python3
"""A stand-in for the part of GitHub that a runner talks to until it listens.

  github.py serve [PORT]       tokens, a session and the long poll for jobs; no
                               job ever comes. Prints a line for each request.
  github.py config URL         a new JIT configuration for a runner at that server

The runner is the real one. Nothing here talks to GitHub or registers anything.
"""

import base64
import json
import subprocess
import sys
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

POLL_SEC = 50  # what GitHub's broker takes to say that there is no job


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def answer(self, code, body=None):
        data = b"" if body is None else json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def handle_any(self):
        path = urlsplit(self.path).path
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        print(f"{time.time():.3f} {self.command} {self.path}", flush=True)
        if path == "/token":
            self.answer(200, {"access_token": "none", "token_type": "bearer", "expires_in": 3600})
        elif path == "/session" and self.command == "POST":
            self.answer(200, {**json.loads(body), "sessionId": str(uuid.uuid4())})
        elif path == "/session":
            self.answer(200, {})
        elif path == "/message":
            time.sleep(POLL_SEC)
            self.answer(202)
        else:
            self.answer(404, {"message": "not here"})

    do_GET = do_POST = do_DELETE = do_PUT = do_PATCH = handle_any

    def log_message(self, *args):
        pass


def rsa_key():
    """A new RSA key, as the runner keeps it."""
    pem = subprocess.run(["openssl", "genrsa", "2048"], check=True, capture_output=True).stdout
    der = subprocess.run(
        ["openssl", "rsa", "-traditional", "-outform", "DER"], input=pem, check=True, capture_output=True
    ).stdout

    def item(at):
        size, at = der[at + 1], at + 2
        if size & 0x80:
            n = size & 0x7F
            size, at = int.from_bytes(der[at : at + n], "big"), at + n
        return at, at + size

    at, end = item(0)
    numbers = []
    while at < end:
        first, at = item(at)
        numbers.append(int.from_bytes(der[first:at], "big"))
    names = ["modulus", "exponent", "d", "p", "q", "dp", "dq", "inverseQ"]
    sizes = [256, 3, 256, 128, 128, 128, 128, 128]
    return {k: base64.b64encode(v.to_bytes(n, "big")).decode() for k, v, n in zip(names, numbers[1:], sizes)}


def jit_config(url):
    files = {
        ".runner": {
            "AgentId": "1",
            "AgentName": "fake",
            "PoolId": "1",
            "PoolName": "Default",
            "WorkFolder": "_work",
            "Ephemeral": "True",
            "UseV2Flow": "True",
            "ServerUrlV2": url + "/",
        },
        ".credentials": {
            "Scheme": "OAuth",
            "Data": {"ClientId": str(uuid.uuid4()), "AuthorizationUrl": url + "/token", "RequireFipsCryptography": "True"},
        },
        ".credentials_rsaparams": rsa_key(),
    }
    return base64.b64encode(
        json.dumps({k: base64.b64encode(json.dumps(v).encode()).decode() for k, v in files.items()}).encode()
    ).decode()


if sys.argv[1:2] == ["serve"]:
    ThreadingHTTPServer(("", int(sys.argv[2] if len(sys.argv) > 2 else 8099)), Handler).serve_forever()
elif sys.argv[1:2] == ["config"] and len(sys.argv) == 3:
    print(jit_config(sys.argv[2].rstrip("/")))
else:
    sys.exit(__doc__)

#!/usr/bin/env python3
"""Local proxy that lets the multica CLI pass Cloudflare Access.

The Multica host sits behind Cloudflare Access. The CLI cannot send an Access token, so it
talks to this proxy on 127.0.0.1, and the proxy forwards every request to the real server
with the `cf-access-token` header that `cloudflared access token` returns.

Usage:
  cf-access-proxy.py --ensure        start it in the background unless it already runs
  cf-access-proxy.py --status        exit 0 when it runs and the upstream answers
  cf-access-proxy.py --stop          stop the background proxy
  cf-access-proxy.py                 run in the foreground

The upstream is `multica.server_url` of the nearest `.workspace/settings.json` (walk up from
the cwd), or `--upstream`. The token never leaves this process: it is not printed or logged.
"""

import argparse
import http.client
import http.server
import json
import os
import pathlib
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request

DEFAULT_PORT = 18765
STATE_DIR = pathlib.Path.home() / ".cache" / "sadensmol-multica"
PID_FILE = STATE_DIR / "cf-access-proxy.pid"
LOG_FILE = STATE_DIR / "cf-access-proxy.log"
HEALTH_PATH = "/__cf_access_proxy/health"
HOP_BY_HOP = {"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te",
              "trailers", "transfer-encoding", "upgrade", "host", "content-length"}


def registry_server_url():
    d = pathlib.Path.cwd()
    for p in [d, *d.parents]:
        f = p / ".workspace" / "settings.json"
        if f.is_file():
            return json.loads(f.read_text()).get("multica", {}).get("server_url")
    return None


class Token:
    def __init__(self, app):
        self.app = app
        self.value = None
        self.at = 0.0
        self.lock = threading.Lock()

    def get(self, refresh=False):
        with self.lock:
            if refresh or not self.value or time.time() - self.at > 60:
                r = subprocess.run(["cloudflared", "access", "token", f"-app={self.app}"],
                                   capture_output=True, text=True)
                tok = r.stdout.strip()
                self.value = tok if r.returncode == 0 and tok.startswith("ey") else None
                self.at = time.time()
            return self.value


def make_handler(upstream, token, port):
    up = urllib.parse.urlsplit(upstream)
    local_hosts = {f"127.0.0.1:{port}", f"localhost:{port}"}

    class Handler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):  # no request log: paths may carry ids, never tokens
            pass

        def _fail(self, code, msg):
            body = json.dumps({"error": msg}).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def _forward(self, body, refresh=False):
            tok = token.get(refresh)
            if not tok:
                return None, f"no Cloudflare Access token: run `cloudflared access login {upstream}`"
            headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP_BY_HOP}
            headers["Host"] = up.netloc
            headers["cf-access-token"] = tok
            if body is not None:
                headers["Content-Length"] = str(len(body))
            conn = http.client.HTTPSConnection(up.hostname, up.port or 443, timeout=300)
            conn.request(self.command, self.path, body=body, headers=headers)
            return conn, conn.getresponse()

        def _handle(self):
            # Only local non-browser clients (the CLI): a web page could reach 127.0.0.1 through
            # DNS rebinding or a cross-origin request, and the proxy adds the Access token.
            if (self.headers.get("Host") not in local_hosts or self.headers.get("Origin")
                    or self.headers.get("Sec-Fetch-Site") or self.headers.get("Sec-Fetch-Mode")):
                return self._fail(403, "forbidden: only local CLI clients")
            if self.path == HEALTH_PATH:
                return self._fail(200, "ok")
            length = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(length) if length else None
            try:
                conn, resp = self._forward(body)
                if conn is None:
                    return self._fail(502, resp)
                loc = resp.getheader("Location") or ""
                if resp.status in (301, 302, 303) and "cloudflareaccess.com" in loc:
                    conn.close()
                    conn, resp = self._forward(body, refresh=True)
                    if conn is None:
                        return self._fail(502, resp)
                    if "cloudflareaccess.com" in (resp.getheader("Location") or ""):
                        conn.close()
                        return self._fail(502, "Cloudflare Access refused the token: run "
                                               f"`cloudflared access login {upstream}`")
                self.send_response(resp.status, resp.reason)
                for k, v in resp.getheaders():
                    if k.lower() not in HOP_BY_HOP:
                        self.send_header(k, v)
                self.send_header("Transfer-Encoding", "chunked")
                self.end_headers()
                while True:
                    chunk = resp.read1(65536) if hasattr(resp, "read1") else resp.read(65536)
                    if not chunk:
                        break
                    self.wfile.write(b"%x\r\n%s\r\n" % (len(chunk), chunk))
                    self.wfile.flush()
                self.wfile.write(b"0\r\n\r\n")
                conn.close()
            except (BrokenPipeError, ConnectionResetError):
                pass
            except Exception as e:  # report the failure to the CLI, without the token
                try:
                    self._fail(502, f"proxy error: {type(e).__name__}: {e}")
                except Exception:
                    pass

        do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = do_HEAD = do_OPTIONS = _handle

    return Handler


def port_open(port):
    with socket.socket() as s:
        s.settimeout(0.5)
        return s.connect_ex(("127.0.0.1", port)) == 0


def status(port, upstream):
    if not port_open(port):
        return 1
    try:
        # Cloudflare answers 403 to the Python-urllib user agent, so send our own.
        req = urllib.request.Request(f"http://127.0.0.1:{port}/api/config",
                                     headers={"User-Agent": "cf-access-proxy"})
        with urllib.request.urlopen(req, timeout=15) as r:
            return 0 if r.status == 200 else 2
    except Exception as e:
        print(f"proxy runs, upstream check failed: {e}", file=sys.stderr)
        return 2


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=DEFAULT_PORT)
    ap.add_argument("--upstream", default=None)
    g = ap.add_mutually_exclusive_group()
    g.add_argument("--ensure", action="store_true")
    g.add_argument("--status", action="store_true")
    g.add_argument("--stop", action="store_true")
    a = ap.parse_args()
    upstream = (a.upstream or registry_server_url() or "").rstrip("/")
    if not upstream.startswith("https://"):
        sys.exit("no upstream: pass --upstream or set multica.server_url in .workspace/settings.json")

    if a.stop:
        if PID_FILE.is_file():
            try:
                os.kill(int(PID_FILE.read_text()), signal.SIGTERM)
            except ProcessLookupError:
                pass
            PID_FILE.unlink(missing_ok=True)
        print("stopped")
        return
    if a.status:
        rc = status(a.port, upstream)
        print({0: "running, upstream ok", 1: "not running", 2: "running, upstream failing"}[rc])
        sys.exit(rc)
    if a.ensure:
        if port_open(a.port):
            print(f"running on http://127.0.0.1:{a.port}")
            return
        STATE_DIR.mkdir(parents=True, exist_ok=True)
        log = open(LOG_FILE, "ab")
        p = subprocess.Popen([sys.executable, "-I", __file__, "--port", str(a.port), "--upstream", upstream],
                             stdout=log, stderr=log, stdin=subprocess.DEVNULL, start_new_session=True)
        PID_FILE.write_text(str(p.pid))
        for _ in range(50):
            if port_open(a.port):
                print(f"started on http://127.0.0.1:{a.port} (pid {p.pid})")
                return
            time.sleep(0.1)
        sys.exit(f"proxy did not start; see {LOG_FILE}")

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", a.port), make_handler(upstream, Token(upstream), a.port))
    srv.daemon_threads = True
    srv.serve_forever()


if __name__ == "__main__":
    main()

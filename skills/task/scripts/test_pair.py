"""Tests for pair.py. Run: python3 -m unittest -v skills/task/scripts/test_pair.py"""

import contextlib
import http.server
import fnmatch
import json
import os
import queue
import re
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.parse
import unittest.mock
from pathlib import Path

HERE = Path(__file__).resolve().parent
PAIR = HERE / "pair.py"
REVIEW_SCRIPTS = HERE.parents[1] / "review" / "scripts"

FAKE_AGTERMCTL = """#!/usr/bin/env python3
import json, os, sys
data = sys.stdin.read() if "--stdin" in sys.argv else None
with open(os.environ["FAKE_AGTERM_LOG"], "a") as f:
    f.write(json.dumps({"argv": sys.argv[1:], "stdin": data}) + "\\n")
if sys.argv[1:3] == ["tree", "--json"]:
    print(open(os.environ["FAKE_AGTERM_TREE"]).read())
elif sys.argv[1:3] == ["session", "new"]:
    print("11111111-2222-3333-4444-555555555555")
else:
    print("ok")
"""


# the variables of the harness the tests may run in; a test sets the ones it needs
HARNESS_ENV = ("CLAUDE_CODE_SESSION_ID", "OPENCODE", "ANTIGRAVITY_AGENT",
               "ANTIGRAVITY_CONVERSATION_ID", "AGY_SESSION_FILE", "TASK_HARNESS")


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def dead_pid():
    proc = subprocess.Popen([sys.executable, "-c", "pass"])
    proc.wait()
    return proc.pid


def make_base(root, writer="claude", session="ses_test", agterm="SID", stage="impl",
              reviewer=None):
    base = Path(root)
    reviewer = reviewer or ("opencode" if writer == "claude" else "claude")
    roles = {"writer": {"kind": writer}, "reviewer": {"kind": reviewer}}
    if reviewer == "opencode":
        roles["reviewer"]["agent"] = "review"
    cfg = {"version": 1, "pair_py": str(PAIR), "roles": roles,
           "opencode": {"session": session}, "agterm_session": agterm}
    if writer == "opencode":
        cfg["opencode_session"] = session
    if stage:
        cfg["stage"] = stage
    (base / ".pair").mkdir(parents=True, exist_ok=True)
    (base / ".pair" / "config.json").write_text(json.dumps(cfg))
    return base


def journal(base):
    """Every record of .pair/bus.jsonl, oldest first."""
    path = Path(base) / ".pair" / "bus.jsonl"
    if not path.exists():
        return []
    return [json.loads(line) for line in path.read_text().splitlines() if line.strip()]


def bus_state(base):
    path = Path(base) / ".pair" / "bus-state.json"
    return json.loads(path.read_text()) if path.exists() else {}


def unread(base, role, ch="main"):
    """The records of one box above its read cursor."""
    seen = bus_state(base).get("read", {}).get(f"{ch}:{role}", 0)
    return [r for r in journal(base) if r["to"] == role and r["ch"] == ch and r["id"] > seen]


def held(base, role):
    return [h["b"] for h in bus_state(base).get("held", {}).get(role, [])]


def queue_record(base, sender, to, body, ch="main"):
    """Append a message to the journal without waking anyone."""
    sys.path.insert(0, str(HERE))
    import pair
    return pair.bus_send(Path(base), sender, to, body, ch)


def sse(event_type, session, **data):
    """An OpenCode 2 event: the session id and the payload are in `data`."""
    return {"type": event_type, "data": {"sessionID": session, **data}}


class StubOpencode:
    """A local stand-in for the OpenCode 2 server that records every request.

    `active` is what GET /api/session/active returns; `push_event` sends one event to
    every open GET /api/event stream; a session in `gone` answers 404.
    """

    def __init__(self):
        self.requests = []
        # (method, path, x-opencode-directory) of every request that named a location
        self.locations = []
        self.sessions = {}
        self.agents = [{"id": "main", "name": "main"}, {"id": "review", "name": "review"}]
        self.commands = [{"name": "task", "description": "task"}]
        # the command route answers a server error after it stored the command, or
        # (drop_commands) without storing it
        self.fail_commands = False
        self.drop_commands = False
        # GET /api/session/<id> answers a body that is not JSON
        self.garbled_sessions = False
        self.created = 0
        # the server plugins of every location: provider-follow is installed
        self.plugins = [{"id": "provider-follow", "source": {"type": "local", "path": "/x"},
                         "state": {"status": "active"}}]
        # how many plugin lists are empty first, as a cold location answers
        self.cold_plugin_reads = 0
        self.fail_prompts = False
        # the request fails after the prompt was queued and delivered
        self.lost_replies = False
        # the request returns no inbox item and nothing is ever stored
        self.drop_prompts = False
        self.messages = {}
        # queued prompts not yet delivered, per session
        self.inbox = {}
        # a prompt waits in the inbox (a long tool call runs) instead of becoming a message
        self.undelivered = False
        # sessions whose DELETE fails with a server error
        self.fail_deletes = set()
        self.active = {}
        self.gone = set()
        self.streams = []
        self.opened = 0
        self.closed = False
        stub = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def _reply(self, code, obj):
                data = b"" if obj is None else json.dumps(obj).encode()
                self.send_response(code)
                self.send_header("content-length", str(len(data)))
                self.end_headers()
                if data:
                    self.wfile.write(data)

            def _record(self, body=None):
                stub.requests.append((self.command, self.path, body))
                location = self.headers.get("x-opencode-directory")
                if location:
                    stub.locations.append((self.command, self.path, location))

            def _session(self):
                """The session id of a /api/session/<id>… path, or None."""
                match = re.match(r"/api/session/(ses_[^/?]+)", self.path)
                return match.group(1) if match else None

            def _stream_events(self):
                self.send_response(200)
                self.send_header("content-type", "text/event-stream")
                self.end_headers()
                self.wfile.write(b'data: {"type":"server.connected","data":{}}\n\n')
                self.wfile.flush()
                events = queue.Queue()
                stub.streams.append(events)
                stub.opened += 1
                try:
                    while not stub.closed:
                        try:
                            event = events.get(timeout=0.1)
                        except queue.Empty:
                            continue
                        if event is None:
                            return
                        self.wfile.write(f"data: {json.dumps(event)}\n\n".encode())
                        self.wfile.flush()
                except OSError:
                    pass  # the client went away
                finally:
                    stub.streams.remove(events)

            def do_GET(self):
                self._record()
                session = self._session()
                if session in stub.gone:
                    self._reply(404, {"_tag": "SessionNotFoundError"})
                    return
                if self.path == "/api/event":
                    self._stream_events()
                    return
                match = re.fullmatch(r"/api/session/([^/]+)/message\?limit=(\d+)&type=user",
                                     self.path)
                if match:
                    stored = stub.messages.get(match.group(1), [])
                    # newest first, like the real list
                    self._reply(200, {"data": stored[::-1][:int(match.group(2))]})
                    return
                if session and self.path == f"/api/session/{session}/inbox":
                    self._reply(200, {"data": stub.inbox.get(session, [])})
                    return
                if self.path.startswith("/api/session?"):
                    # session.list: the sessions of one directory (of all without one),
                    # newest first
                    query = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(self.path).query))
                    found = [info for info in stub.sessions.values()
                             if query.get("directory") in (
                                 None, (info.get("location") or {}).get("directory"))
                             and not (query.get("parentID") == "null" and info.get("parentID"))
                             and not (query.get("archived") == "false"
                                      and (info.get("archived")
                                           or (info.get("time") or {}).get("archived")))]
                    found.sort(key=lambda info: -(info.get("time") or {}).get("updated", 0))
                    self._reply(200, {"data": found, "cursor": {"previous": None, "next": None}})
                    return
                if session and self.path == f"/api/session/{session}" and stub.garbled_sessions:
                    body = b"<html>bad gateway</html>"
                    self.send_response(200)
                    self.send_header("content-length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if session and self.path == f"/api/session/{session}":
                    self._reply(200, {"data": stub.sessions.get(
                        session, {"id": session, "agent": "review"})})
                    return
                if self.path == "/api/plugin" and stub.cold_plugin_reads:
                    stub.cold_plugin_reads -= 1
                    self._reply(200, {"data": []})
                    return
                replies = {"/api/info": {"version": "2.5.1"},
                           "/api/session/active": {"data": stub.active},
                           "/api/agent": {"data": stub.agents},
                           "/api/plugin": {"data": stub.plugins},
                           "/api/command": {"data": stub.commands}}
                if self.path in replies:
                    self._reply(200, replies[self.path])
                else:
                    self._reply(404, {"_tag": "NotFound"})

            def do_DELETE(self):
                self._record()
                session = self._session()
                if session in stub.gone:
                    self._reply(404, {"_tag": "SessionNotFoundError"})
                    return
                if session in stub.fail_deletes:
                    self._reply(500, {"_tag": "UnknownError"})
                    return
                stub.gone.add(session)
                self._reply(204, None)

            def do_PATCH(self):
                size = int(self.headers.get("content-length") or 0)
                body = json.loads(self.rfile.read(size)) if size else None
                self._record(body)
                session = self._session()
                if session in stub.gone:
                    self._reply(404, {"_tag": "SessionNotFoundError"})
                    return
                stub.sessions.setdefault(session, {"id": session}).update(body or {})
                self._reply(204, None)

            def do_POST(self):
                size = int(self.headers.get("content-length") or 0)
                body = json.loads(self.rfile.read(size)) if size else None
                self._record(body)
                session = self._session()
                if session in stub.gone:
                    self._reply(404, {"_tag": "SessionNotFoundError"})
                elif self.path == "/api/session":
                    # session.create: the stored session, wrapped in data
                    stub.created += 1
                    info = {"id": f"ses_created{stub.created}", **body}
                    stub.sessions[info["id"]] = info
                    self._reply(200, {"data": info})
                elif re.fullmatch(r"/api/session/[^/]+/(agent|model)", self.path):
                    self._reply(204, None)
                elif self.path.endswith("/prompt"):
                    if stub.drop_prompts:
                        self._reply(200, {"data": None})
                        return
                    if stub.undelivered:
                        stub.inbox.setdefault(session, []).append(
                            {"id": "inb_1", "sessionID": session, "type": "user",
                             "payload": {"text": body["text"]}})
                        stored = [{"id": "inb_1"}]
                    elif not stub.fail_prompts:
                        stored = stub.messages.setdefault(session, [])
                        stored.append({"id": f"msg_{len(stored) + 1}", "type": "user",
                                       "text": body["text"]})
                    if stub.fail_prompts or stub.lost_replies:
                        self._reply(500, {"_tag": "UnknownError"})
                        return
                    self._reply(200, {"data": {
                        "id": stored[-1]["id"], "sessionID": session, "type": "user",
                        "payload": {"text": body["text"]}, "delivery": "steer"}})
                elif self.path.endswith("/interrupt"):
                    self._reply(200, {"interrupted": session in stub.active})
                elif session and self.path == f"/api/session/{session}/command":
                    if not stub.drop_commands:
                        stored = stub.messages.setdefault(session, [])
                        stored.append({"id": f"msg_{len(stored) + 1}", "type": "user",
                                       "text": f"/{body['name']} {body['text']}"})
                    failed = stub.fail_commands or stub.drop_commands
                    self._reply(500 if failed else 204,
                                {"_tag": "UnknownError"} if failed else None)
                elif self.path == "/api/location/reload":
                    self._reply(204, None)
                else:
                    self._reply(404, {"_tag": "NotFound"})

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.server.server_address[1]
        self.url = f"http://127.0.0.1:{self.port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def prompts(self):
        return [body for method, path, body in self.requests
                if method == "POST" and path.endswith("/prompt")]

    def prompt_texts(self):
        return [body["text"] for body in self.prompts()]

    def api_calls(self):
        """The OpenCode 2 requests (`/api/…`), in order."""
        return [r for r in self.requests if r[1].startswith("/api/")]

    def calls(self):
        """The requests that change something: no reads, no event streams."""
        return [r for r in self.requests if r[0] != "GET"]

    def wait_for_stream(self, count=1):
        """Block until `count` event streams were opened since the start."""
        deadline = time.monotonic() + 10
        while self.opened < count:
            if time.monotonic() > deadline:
                raise AssertionError("no client opened the event stream")
            time.sleep(0.02)

    def push_event(self, event):
        for events in list(self.streams):
            events.put(event)

    def end_streams(self):
        for events in list(self.streams):
            events.put(None)

    def close(self):
        self.closed = True
        self.end_streams()
        self.server.shutdown()
        self.server.server_close()


class PairTestCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.log = self.root / "agterm.log"
        self.tree = self.root / "tree.json"
        fake = self.root / "fake-agtermctl"
        fake.write_text(FAKE_AGTERMCTL)
        fake.chmod(fake.stat().st_mode | stat.S_IEXEC)
        self.env = {"AGTERMCTL": str(fake), "FAKE_AGTERM_LOG": str(self.log),
                    "FAKE_AGTERM_TREE": str(self.tree),
                    # no test reaches the user's OpenCode: a stub, or nothing that answers
                    "PAIR_OPENCODE_URL": f"http://127.0.0.1:{free_port()}",
                    # claude transcripts (--resume or --session-id) live here, not in ~/.claude
                    "CLAUDE_CONFIG_DIR": str(self.root / "claude"),
                    # agy conversations (--conversation) live here, not in ~/.gemini
                    "AGY_DATA_DIR": str(self.root / "agy"),
                    "PAIR_STAGE_SETTLE_SECONDS": "0"}
        self.base_dir = self.root / "wt"
        self.base_dir.mkdir()

    def tearDown(self):
        self.tmp.cleanup()

    def serve_opencode(self):
        """A stub OpenCode 2 server that pair.py reaches from now on."""
        stub = StubOpencode()
        self.addCleanup(stub.close)
        self.env["PAIR_OPENCODE_URL"] = stub.url
        return stub

    def opencode_down(self):
        """From now on pair.py reaches an address where nothing answers."""
        self.env["PAIR_OPENCODE_URL"] = f"http://127.0.0.1:{free_port()}"

    def signed_in(self, *providers):
        """An `opencode` whose `auth list` has a sign-in for these providers only."""
        bin_dir = self.root / "auth-bin"
        bin_dir.mkdir(exist_ok=True)
        entries = json.dumps([{"id": p, "name": p, "connections": [{"id": "c1"}]}
                              for p in providers])
        tool = bin_dir / "opencode"
        tool.write_text(f"#!/bin/sh\necho \"$*\" >> {self.root / 'auth.log'}\n"
                        f"[ \"$1 $2\" = 'auth list' ] && echo '{entries}' && exit 0\nexit 1\n")
        tool.chmod(tool.stat().st_mode | stat.S_IEXEC)
        self.env["PATH"] = f"{bin_dir}{os.pathsep}{os.environ['PATH']}"

    def run_pair(self, *args, stdin=None, cwd=None):
        env = dict(os.environ)
        # the tests may run inside a Claude Code session, an OPENCODE=1 shell or agy
        for name in HARNESS_ENV:
            env.pop(name, None)
        env.update(self.env)
        return subprocess.run([sys.executable, str(PAIR), *args], input=stdin,
                              capture_output=True, text=True, env=env, cwd=cwd, timeout=60)

    def popen_pair(self, *args):
        """Start pair.py in the background; the test reads its result with communicate."""
        env = dict(os.environ)
        for name in HARNESS_ENV:
            env.pop(name, None)
        env.update(self.env)
        proc = subprocess.Popen([sys.executable, str(PAIR), *args], stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True, env=env)

        def stop():
            if proc.poll() is None:
                proc.kill()
            proc.wait()
            proc.stdout.close()
            proc.stderr.close()
        self.addCleanup(stop)
        return proc

    def agterm_calls(self):
        if not self.log.exists():
            return []
        return [json.loads(line) for line in self.log.read_text().splitlines()]


class MailboxTests(PairTestCase):
    def test_two_messages_to_a_listening_claude_arrive_in_order(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        for body in ("first", "second"):
            r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin=body)
            self.assertEqual(r.returncode, 0, r.stderr)
            self.assertTrue(json.loads(r.stdout)["delivered"])
        r = self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "5")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("[pair#1 reviewer] first\n[pair#2 reviewer] second", r.stdout)
        self.assertEqual(unread(base, "writer"), [])

    def test_claude_without_waiter_queues_warns_and_marks_blocked(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="hi")
        self.assertEqual(r.returncode, 3)
        self.assertIn("not listening", r.stderr)
        self.assertEqual([m["b"] for m in unread(base, "writer")], ["hi"])
        self.assertIn({"argv": ["session", "status", "blocked", "--target", "SID", "--pane", "left"],
                       "stdin": None}, self.agterm_calls())
        r = self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "5")
        self.assertIn("[pair#1 reviewer] hi", r.stdout)

    def test_dead_waiter_pid_counts_as_not_listening(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{dead_pid()}\n")
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="hi")
        self.assertEqual(r.returncode, 3)

    def test_opencode_target_gets_one_prompt_its_session_queues(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin", stdin="step 1 ready")
        self.assertEqual(r.returncode, 0, r.stderr)
        # the agent belongs to the session: the prompt carries only the text
        self.assertEqual(stub.calls(), [
            ("POST", "/api/session/ses_test/prompt", {"text": "[pair#1 writer] step 1 ready"})])
        self.assertEqual(unread(base, "reviewer"), [])

    def test_opencode_down_keeps_message_then_next_send_flushes_in_order(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin", stdin="first")
        self.assertEqual(r.returncode, 1)
        self.assertIn("REVIEWER DOWN", r.stderr)
        self.assertEqual(len(unread(base, "reviewer")), 1)
        calls = [c["argv"] for c in self.agterm_calls()]
        self.assertIn(["session", "status", "blocked", "--target", "SID", "--pane", "right"], calls)
        self.assertTrue(any(argv[0] == "notify" for argv in calls))
        stub = self.serve_opencode()
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin", stdin="second")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([p["text"] for p in stub.prompts()],
                         ["[pair#1 writer] first\n[pair#2 writer] second"])

    def test_body_is_delivered_verbatim(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        body = 'He said "don\'t" — ok\nline 2 ✓ $(rm -rf /)'
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin", stdin=body)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(stub.prompts()[0]["text"], "[pair#1 writer] " + body)

    def test_user_request_label_only_from_reviewer(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--user-request",
                          "--stdin", stdin="add a retry")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "5")
        self.assertIn("[pair#1 reviewer user-request] add a retry", r.stdout)
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--user-request",
                          "--stdin", stdin="x")
        self.assertEqual(r.returncode, 1)
        self.assertIn("--user-request", r.stderr)

    def test_empty_body_is_refused_and_nothing_written(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="   \n")
        self.assertEqual(r.returncode, 1)
        self.assertEqual(journal(base), [])

    def test_oversized_body_is_spilled_to_a_file_and_its_path_sent(self):
        # retro 2026-12-20: 26 sends failed on the limit and were trimmed by hand
        base = make_base(self.base_dir, writer="claude")
        body = "QUESTION: " + "x" * 5000 + "\nsecond line"
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin=body)
        self.assertIn(r.returncode, (0, 3), r.stderr)
        files = sorted((base / ".pair/files").glob("send-*.md"))
        self.assertEqual(len(files), 1)
        self.assertEqual(files[0].read_text(encoding="utf-8"), body + "\n")
        sent = journal(base)[-1]["b"]
        self.assertTrue(sent.startswith("QUESTION: x"))
        self.assertIn(str(files[0]), sent)
        self.assertLessEqual(len(sent.encode("utf-8")), 4000)

    def test_a_send_wakes_a_waiting_claude_at_once(self):
        base = make_base(self.base_dir, writer="claude", session=None)
        waiter = self.popen_pair("wait", "--base", str(base), "--role", "writer",
                                 "--timeout", "10")
        pid_file = base / ".pair/waiter-writer.pid"
        deadline = time.monotonic() + 10
        while not (pid_file.exists() and pid_file.read_text().strip() == str(waiter.pid)):
            self.assertLess(time.monotonic(), deadline, "the waiter never wrote its pid")
            time.sleep(0.02)
        time.sleep(0.1)  # inside its first 1 s watch: a poll would wake ~0.9 s later
        self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="hi")
        out, _ = waiter.communicate(timeout=10)
        woke = time.time()
        self.assertEqual(waiter.returncode, 0)
        self.assertIn("[pair#1 reviewer] hi", out)
        [rec] = journal(base)
        self.assertLess(woke - rec["ts"] / 1000, 0.5, "the wait did not wake on the append")

    def test_wait_timeout_returns_4_and_removes_its_pid_file(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "1")
        self.assertEqual(r.returncode, 4)
        self.assertFalse((base / ".pair/waiter-writer.pid").exists())

    def test_base_is_found_from_a_subdirectory(self):
        base = make_base(self.base_dir, writer="claude")
        sub = base / "repo" / "pkg"
        sub.mkdir(parents=True)
        r = self.run_pair("status", cwd=str(sub))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["base"], str(base.resolve()))

    def test_status_reports_kinds_reachability_and_unread(self):
        base = make_base(self.base_dir, writer="claude")
        self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="hi")
        out = json.loads(self.run_pair("status", "--base", str(base)).stdout)
        self.assertEqual(out["roles"]["writer"],
                         {"kind": "claude", "pane": "left", "reachable": False, "unread": 1})
        self.assertEqual(out["roles"]["reviewer"]["reachable"], False)


    def test_a_prompt_opencode_did_not_take_fails_the_send_and_stays_queued(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        self.env["PAIR_CONFIRM_SECONDS"] = "0.5"
        for queued, failure in enumerate(("fail_prompts", "drop_prompts"), start=1):
            setattr(stub, failure, True)
            r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                              stdin="ANSWER: step 1 ready")
            setattr(stub, failure, False)
            self.assertEqual(r.returncode, 1)
            self.assertIn("did not take the prompt", r.stderr)
            self.assertEqual(len(unread(base, "reviewer")), queued)
        r = self.run_pair("flush", "--base", str(base), "--to", "reviewer")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([m["text"] for m in stub.messages["ses_test"]],
                         ["[pair#1 writer] ANSWER: step 1 ready\n[pair#2 writer] ANSWER: step 1 ready"])
        self.assertEqual(unread(base, "reviewer"), [])

    def test_a_prompt_whose_reply_was_lost_counts_while_it_waits_in_the_inbox(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        self.env["PAIR_CONFIRM_SECONDS"] = "0.5"
        stub.lost_replies = stub.undelivered = True
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: 3 or 5?")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(unread(base, "reviewer"), [])
        self.assertIn(("GET", "/api/session/ses_test/inbox", None), stub.requests)
        self.assertEqual(stub.prompt_texts(), ["[pair#1 writer] QUESTION: 3 or 5?"])

    def test_a_prompt_whose_reply_was_lost_counts_once_the_session_stored_it(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        stub.lost_replies = True
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: 3 or 5?")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(unread(base, "reviewer"), [])
        self.assertIn(("GET", "/api/session/ses_test/message?limit=20&type=user", None),
                      stub.requests)
        self.assertEqual(stub.prompt_texts(), ["[pair#1 writer] QUESTION: 3 or 5?"])

    def test_a_writer_decision_on_the_main_channel_is_refused_with_an_opencode_reviewer(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        for body in ("DECISION: retry policy", "VIEW: .pair/files/v.md", "MERGE: take both"):
            with self.subTest(body=body):
                r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                                  stdin=body)
                self.assertEqual(r.returncode, 7)
                self.assertIn("liaison thread", r.stderr)
        self.assertEqual(journal(base), [])
        self.assertEqual(stub.prompts(), [])
        for body in ("FYI: running task finish", ".pair/files/cr-quality-1.md"):
            r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                              stdin=body)
            self.assertEqual(r.returncode, 0, r.stderr)

    def test_decisions_stay_on_the_main_channel_without_threads(self):
        base = make_base(self.base_dir, writer="opencode")
        (base / ".pair" / "waiter-reviewer.pid").write_text(f"{os.getpid()}\n")
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="DECISION: retry policy")
        self.assertEqual(r.returncode, 0, r.stderr)


class ClearRecoveryTests(PairTestCase):
    """A /clear keeps the Claude process, its old waiter and a drifted OpenCode pane."""

    def start_waiter(self, base):
        env = dict(os.environ)
        env.update(self.env)
        proc = subprocess.Popen([sys.executable, str(PAIR), "wait", "--base", str(base),
                                 "--role", "writer", "--timeout", "30"],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env)
        self.addCleanup(lambda: proc.poll() is None and proc.kill())
        pid_file = base / ".pair" / "waiter-writer.pid"
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if pid_file.exists() and pid_file.read_text().strip() == str(proc.pid):
                return proc
            time.sleep(0.05)
        self.fail("the first waiter never wrote its pid file")

    def test_new_wait_retires_the_old_waiter_which_says_not_to_restart(self):
        base = make_base(self.base_dir, writer="claude")
        old = self.start_waiter(base)
        new = self.start_waiter(base)
        out, _ = old.communicate(timeout=10)
        self.assertEqual(old.returncode, 0)
        self.assertIn("SUPERSEDED", out)
        self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="hi")
        out, _ = new.communicate(timeout=10)
        self.assertIn("[pair#1 reviewer] hi", out)

    def test_wait_leaves_a_recycled_pid_alone(self):
        base = make_base(self.base_dir, writer="claude")
        other = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])
        self.addCleanup(other.kill)
        (base / ".pair" / "waiter-writer.pid").write_text(f"{other.pid}\n")
        self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "0.2")
        self.assertIsNone(other.poll())

    def test_session_start_retires_the_waiter_and_rearms(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        old = self.start_waiter(base)
        r = self.run_pair("session-start", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"hook_event_name": "SessionStart", "source": "clear"}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("PAIR MODE resumed after /clear", r.stdout)
        self.assertIn(f"wait --base {base.resolve()} --role writer", r.stdout)
        self.assertIn("run_in_background", r.stdout)
        self.assertIn("put the reviewer pane back on the pair session", r.stdout)
        old.communicate(timeout=10)
        self.assertEqual(old.returncode, 0)
        # the pane plugin keeps the pane on the pair session: the server gets no request
        self.assertEqual(stub.calls(), [])

    def test_session_start_outside_pair_mode_is_silent(self):
        r = self.run_pair("session-start", "--role", "writer", cwd=str(self.base_dir))
        self.assertEqual((r.returncode, r.stdout), (0, ""))


class FollowWaitTests(PairTestCase):
    """wait --follow runs under the Monitor tool: one event per batch, no re-arm."""

    def start_follow(self, base):
        env = dict(os.environ)
        env.update(self.env)
        proc = subprocess.Popen([sys.executable, str(PAIR), "wait", "--follow", "--base",
                                 str(base), "--role", "writer", "--timeout", "30"],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env)
        self.addCleanup(lambda: proc.poll() is None and proc.kill())
        lines = []
        threading.Thread(target=lambda: lines.extend(iter(proc.stdout.readline, "")),
                         daemon=True).start()
        pid_file = base / ".pair" / "waiter-writer.pid"
        deadline = time.monotonic() + 10
        while not (pid_file.exists() and pid_file.read_text().strip() == str(proc.pid)):
            self.assertLess(time.monotonic(), deadline, "the follow waiter never wrote its pid")
            time.sleep(0.05)
        return proc, lines

    def wait_for_line(self, lines, text):
        deadline = time.monotonic() + 10
        while not any(text in line for line in lines):
            self.assertLess(time.monotonic(), deadline, f"no line with {text!r} in {lines}")
            time.sleep(0.05)

    def send(self, base, body):
        return self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin=body)

    def test_follow_wait_delivers_every_batch_and_keeps_listening(self):
        base = make_base(self.base_dir, writer="claude")
        proc, lines = self.start_follow(base)
        self.assertTrue(json.loads(self.send(base, "one").stdout)["delivered"])
        self.wait_for_line(lines, "[pair#1 reviewer] one")
        self.assertIsNone(proc.poll())
        r = self.send(base, "two")
        self.assertEqual(json.loads(r.stdout), {"sent": json.loads(r.stdout)["sent"],
                                                "delivered": True})
        self.wait_for_line(lines, "[pair#2 reviewer] two")
        self.assertIsNone(proc.poll())
        self.assertFalse(any("Start the wait again" in line for line in lines))
        self.assertEqual(unread(base, "writer"), [])

    def test_killed_follow_waiter_exits_silently_and_frees_its_pid_file(self):
        base = make_base(self.base_dir, writer="claude")
        proc, lines = self.start_follow(base)
        proc.terminate()
        proc.wait(timeout=10)
        self.assertEqual(proc.returncode, 0)
        time.sleep(0.2)
        self.assertNotIn("SUPERSEDED", "".join(lines))
        self.assertFalse((base / ".pair/waiter-writer.pid").exists())

    def test_a_new_follow_waiter_supersedes_the_old_one(self):
        base = make_base(self.base_dir, writer="claude")
        old, old_lines = self.start_follow(base)
        new, new_lines = self.start_follow(base)
        old.wait(timeout=10)
        time.sleep(0.2)
        self.assertIn("SUPERSEDED", "".join(old_lines))
        self.assertIsNone(new.poll())
        self.send(base, "after")
        self.wait_for_line(new_lines, "[pair#1 reviewer] after")


class UserPromptHookTests(PairTestCase):
    def hook(self, base, role, prompt):
        return self.run_pair("user-prompt", "--base", str(base), "--role", role,
                             stdin=json.dumps({"prompt": prompt, "hook_event_name": "UserPromptSubmit"}))

    def test_writer_prompt_is_not_forwarded_to_the_reviewer_and_reminds_the_writer(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.hook(base, "writer", "why not subscribe in the constructor? you think otherwise?")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(stub.prompts(), [])
        self.assertIn("PAIR MODE: pair.py does not forward user messages to the reviewer", r.stdout)
        self.assertIn("liaison", r.stdout)
        self.assertNotIn("{", r.stdout)
        self.assertLess(len(r.stdout), 700)

    def test_reminder_without_threads_keeps_the_view_rule_and_is_short(self):
        self.serve_opencode()
        base = make_base(self.base_dir, writer="opencode")
        (base / ".pair" / "waiter-reviewer.pid").write_text(f"{os.getpid()}\n")
        r = self.hook(base, "reviewer", "is this right?")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("DECISION: user asked:", r.stdout)
        self.assertIn("FYI: running", r.stdout)
        self.assertLess(len(r.stdout), 650)

    def test_reviewer_prompt_is_queued_for_the_claude_writer(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.hook(base, "reviewer", "is this right?")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "5")
        self.assertIn("The user said to the reviewer (context only, never send an ack: a "
                      "STOP: only when its answer or change is wrong): is this right?", r.stdout)

    def test_long_prompt_goes_through_a_file(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        prompt = "x" * 5000
        self.assertEqual(self.hook(base, "reviewer", prompt).returncode, 0)
        [msg] = unread(base, "writer")
        text = msg["b"]
        self.assertIn("long message, read it in", text)
        path = Path(text.split("read it in ", 1)[1].rstrip(")\n"))
        self.assertEqual(path.read_text().strip(), prompt)

    def test_secrets_in_the_prompt_are_redacted_before_forwarding(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        token = "aB3dE6gH9jK2mN5pQ8sT1vW4yZ7"  # pragma: allowlist secret
        prompt = f"this is a token for production: {token}\nAPI_KEY=hunter2secret path a/b/{token}x"
        self.assertEqual(self.hook(base, "reviewer", prompt).returncode, 0)
        [msg] = unread(base, "writer")
        text = msg["b"]
        self.assertNotIn(f": {token}", text)
        self.assertNotIn("hunter2secret", text)
        self.assertIn("this is a token for production: [REDACTED]", text)
        self.assertIn(f"a/b/{token}x", text)  # paths stay readable

    def test_uuid_keys_pasted_under_a_key_label_are_redacted(self):
        key = "11111111-2222-3333-4444-555555555555"  # pragma: allowlist secret
        for prompt in (f"this is prod api key:\n{key}", f"prod key: {key}",
                       f"these are the keys:\n{key}\n{key}", "api key abcdef123456"):
            with self.subTest(prompt=prompt):
                base = make_base(self.base_dir / str(abs(hash(prompt))), writer="claude")
                (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
                self.assertEqual(self.hook(base, "reviewer", prompt).returncode, 0)
                [msg] = unread(base, "writer")
                text = msg["b"]
                self.assertNotIn(key, text)
                self.assertNotIn("abcdef123456", text)

    def test_uuid_without_a_key_label_stays_readable(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        cid = "11111111-2222-3333-4444-555555555555"
        self.assertEqual(self.hook(base, "reviewer", f"check cid: {cid}").returncode, 0)
        [msg] = unread(base, "writer")
        self.assertIn(cid, msg["b"])

    def test_failure_never_blocks_the_prompt_and_says_so(self):
        r = self.hook(self.base_dir, "writer", "hello")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("could NOT forward", r.stdout)

    def test_writer_prompt_queues_nothing_for_an_unreachable_reviewer(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.hook(base, "writer", "hello")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("does not forward user messages to the reviewer", r.stdout)
        self.assertEqual(journal(base), [])

    def test_empty_prompt_does_nothing(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.hook(base, "reviewer", "   ")
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(journal(base), [])

    def test_task_notification_is_not_forwarded(self):
        base = make_base(self.base_dir, writer="claude")
        r = self.hook(base, "writer", "<task-notification>\n<task-id>b1</task-id>\n"
                                      "<status>completed</status>\n</task-notification>")
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(journal(base), [])


    def test_writer_prompt_lists_the_threads_it_may_continue_newest_first(self):
        self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        for topic, files in (("retry policy", "svc/a.go"), ("plan outline", "PLAN.md")):
            r = self.run_pair("thread", "open", "--base", str(base), "--topic", topic,
                              "--files", files, "--stdin", stdin="DECISION: " + topic)
            self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("thread", "close", "--base", str(base), "--id", "t1", "--status",
                          "agreed", "--stdin", stdin="retry 3 times with jitter in svc/a.go\nmore")
        self.assertEqual(r.returncode, 0, r.stderr)
        # a thread of an earlier reviewer process: its subagent is gone
        stale = base / ".pair/threads/t3"
        stale.mkdir(parents=True)
        (stale / "meta.json").write_text(json.dumps({
            "id": "t3", "topic": "old topic", "files": ["x.go"], "status": "closed",
            "reviewer_session": "ses_gone", "pair_session": "ses_old", "created_ms": 0}))
        r = self.hook(base, "writer", "and the retry: what about the timeout?")
        self.assertEqual(r.returncode, 0, r.stderr)
        out = r.stdout
        self.assertIn("PAIR THREADS, newest first:", out)
        self.assertRegex(out, r"t2 open \d+s: plan outline \[PLAN.md\]")
        self.assertRegex(out, r"t1 agreed \d+s: retry policy \[svc/a.go\] decided: retry 3 "
                              r"times with jitter in svc/a.go\n")
        self.assertLess(out.index("t2 open"), out.index("t1 agreed"))
        self.assertNotIn("old topic", out)
        self.assertIn("SendMessage", out)
        self.assertIn("thread: resume <id>", out)
        self.assertIn("thread: new", out)

    def test_reviewer_prompt_has_no_thread_routing(self):
        base = make_base(self.base_dir, writer="opencode")
        (base / ".pair/threads/t1").mkdir(parents=True)
        (base / ".pair/threads/t1/meta.json").write_text(json.dumps({
            "id": "t1", "topic": "x", "files": ["a"], "status": "open",
            "pair_session": "ses_test", "created_ms": 0}))
        r = self.hook(base, "reviewer", "why?")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertNotIn("PAIR THREADS", r.stdout)


class WaiterGuardTests(PairTestCase):
    """The writer's wait exits after each batch or dies; the hooks catch one not restarted."""

    def guard(self, base, event, **extra):
        payload = {"hook_event_name": event, **extra}
        return self.run_pair("guard", "--base", str(base), "--role", "writer",
                             stdin=json.dumps(payload))

    def queue(self, base, *bodies):
        for body in bodies:
            self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin=body)

    def test_live_waiter_is_silent(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.guard(base, "PostToolUse", tool_name="Bash")
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def transcript(self, *entries):
        path = Path(self.base_dir) / "transcript.jsonl"
        path.write_text("".join(json.dumps(e) + "\n" for e in entries))
        return str(path)

    def test_stop_that_asks_in_chat_is_blocked_once(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        path = self.transcript(
            {"type": "user", "message": {"content": "fix the bug"}},
            {"type": "assistant", "message": {"content": [
                {"type": "text", "text": "Fixed it. Shall I also rename the helper?"}]}})
        r = self.guard(base, "Stop", transcript_path=path)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["decision"], "block")
        self.assertIn("PAIR STOP CHECK", r.stdout)
        r = self.guard(base, "Stop", transcript_path=path, stop_hook_active=True)
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_stop_after_an_ask_user_call_or_a_plain_report_passes(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        asked = self.transcript(
            {"type": "user", "message": {"content": "deploy?"}},
            {"type": "assistant", "message": {"content": [
                {"type": "tool_use", "name": "AskUserQuestion", "input": {}}]}},
            {"type": "assistant", "message": {"content": [
                {"type": "text", "text": "I am waiting for your answer."}]}})
        r = self.guard(base, "Stop", transcript_path=asked)
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        plain = self.transcript(
            {"type": "user", "message": {"content": "fix the bug"}},
            {"type": "assistant", "message": {"content": [
                {"type": "text", "text": "Fixed in svc/a.go; tests pass."}]}})
        r = self.guard(base, "Stop", transcript_path=plain)
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_dead_waiter_hands_over_the_backlog_in_order_and_says_to_rearm(self):
        base = make_base(self.base_dir, writer="claude")
        self.queue(base, "first", "second")
        r = self.guard(base, "PostToolUse", tool_name="Bash")
        self.assertEqual(r.returncode, 0, r.stderr)
        out = json.loads(r.stdout)["hookSpecificOutput"]
        self.assertEqual(out["hookEventName"], "PostToolUse")
        text = out["additionalContext"]
        self.assertIn("[pair#1 reviewer] first\n[pair#2 reviewer] second", text)
        self.assertIn(f"wait --base {base.resolve()} --role writer", text)
        self.assertEqual(unread(base, "writer"), [])

    def test_dead_waiter_without_backlog_still_says_to_rearm(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{dead_pid()}\n")
        r = self.guard(base, "PostToolUse", tool_name="Read")
        text = json.loads(r.stdout)["hookSpecificOutput"]["additionalContext"]
        self.assertIn("PAIR WAITER DOWN", text)
        self.assertNotIn("PAIR MESSAGES", text)

    def test_subagent_tool_calls_never_take_the_writers_messages(self):
        base = make_base(self.base_dir, writer="claude")
        self.queue(base, "first")
        r = self.guard(base, "PostToolUse", tool_name="Bash", agent_id="a1b2")
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(len(unread(base, "writer")), 1)

    def test_the_monitor_call_that_starts_the_waiter_is_not_nagged(self):
        base = make_base(self.base_dir, writer="claude")
        self.queue(base, "first")
        r = self.guard(base, "PostToolUse", tool_name="Monitor")
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(len(unread(base, "writer")), 1)

    def test_the_background_shell_call_that_starts_the_wait_is_not_nagged(self):
        base = make_base(self.base_dir, writer="claude")
        self.queue(base, "first")
        r = self.guard(base, "PostToolUse", tool_name="Bash", tool_input={
            "command": f"python3 '{PAIR}' wait --base {base} --role writer",
            "run_in_background": True})
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(len(unread(base, "writer")), 1)
        r = self.guard(base, "PostToolUse", tool_name="Bash", tool_input={
            "command": f"python3 {PAIR} thread wait --base {base} --id t1"})
        self.assertIn("PAIR WAITER DOWN", r.stdout, "a thread wait does not start the waiter")

    def handling(self, base, age):
        (base / ".pair" / "waiter-writer.pid").write_text(f"handling {int(time.time() - age)}\n")

    def test_a_wait_that_just_delivered_a_batch_is_silent_during_the_grace(self):
        base = make_base(self.base_dir, writer="claude")
        self.handling(base, 5)
        self.queue(base, "next")
        r = self.guard(base, "PostToolUse", tool_name="Read")
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(len(unread(base, "writer")), 1)

    def test_a_wait_not_started_again_after_its_batch_is_down_after_the_grace(self):
        base = make_base(self.base_dir, writer="claude")
        self.handling(base, 120)
        self.queue(base, "next")
        r = self.guard(base, "PostToolUse", tool_name="Read")
        text = json.loads(r.stdout)["hookSpecificOutput"]["additionalContext"]
        self.assertIn("[pair#1 reviewer] next", text)
        self.assertIn("PAIR WAITER DOWN", text)
        self.assertEqual(unread(base, "writer"), [])

    def test_a_stop_after_a_batch_without_a_new_wait_is_blocked_once(self):
        base = make_base(self.base_dir, writer="claude")
        self.handling(base, 5)
        r = self.guard(base, "Stop", stop_hook_active=False)
        out = json.loads(r.stdout)
        self.assertEqual(out["decision"], "block")
        self.assertIn("PAIR WAITER DOWN", out["reason"])
        r = self.guard(base, "Stop", stop_hook_active=True)
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_an_idle_agent_may_stop_after_its_last_batch(self):
        base = make_base(self.base_dir, writer="claude")
        self.handling(base, 5)
        self.idle(base)
        r = self.guard(base, "Stop", stop_hook_active=False)
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_stop_without_a_waiter_is_blocked_once(self):
        base = make_base(self.base_dir, writer="claude")
        self.queue(base, "first")
        r = self.guard(base, "Stop", stop_hook_active=False)
        out = json.loads(r.stdout)
        self.assertEqual(out["decision"], "block")
        self.assertIn("[pair#1 reviewer] first", out["reason"])
        self.assertIn(" wait --base", out["reason"])
        r = self.guard(base, "Stop", stop_hook_active=True)
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_outside_pair_mode_is_silent(self):
        r = self.guard(self.base_dir, "PostToolUse", tool_name="Bash")
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def idle(self, base):
        r = self.run_pair("idle", "--base", str(base), "--role", "writer")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("PAIR IDLE", r.stdout)

    def test_idle_stops_the_waiter_and_quiets_the_hooks(self):
        base = make_base(self.base_dir, writer="claude")
        waiter = subprocess.Popen([sys.executable, str(PAIR), "wait", "--follow", "--base", str(base),
                                   "--role", "writer"], stdout=subprocess.PIPE, text=True)
        self.addCleanup(waiter.kill)
        deadline = time.monotonic() + 10
        while not (base / ".pair" / "waiter-writer.pid").exists() and time.monotonic() < deadline:
            time.sleep(0.05)
        self.idle(base)
        waiter.communicate(timeout=10)
        r = self.guard(base, "PostToolUse", tool_name="Read")
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        r = self.guard(base, "Stop", stop_hook_active=False)
        self.assertEqual((r.returncode, r.stdout), (0, ""), "an idle agent may stop without a waiter")

    def test_idle_still_hands_over_a_queued_message_and_ends_idle(self):
        base = make_base(self.base_dir, writer="claude")
        self.idle(base)
        self.queue(base, "first")
        r = self.guard(base, "Stop", stop_hook_active=False)
        out = json.loads(r.stdout)
        self.assertEqual(out["decision"], "block")
        self.assertIn("[pair#1 reviewer] first", out["reason"])
        self.assertIn("PAIR WAITER DOWN", out["reason"])
        self.assertFalse((base / ".pair" / "idle-writer").exists())

    def test_a_user_message_ends_idle_and_says_to_rearm(self):
        base = make_base(self.base_dir, writer="claude")
        self.idle(base)
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "next task"}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("PAIR WAITER DOWN", r.stdout)
        self.assertFalse((base / ".pair" / "idle-writer").exists())

    def test_a_task_notification_does_not_end_idle(self):
        base = make_base(self.base_dir, writer="claude")
        self.idle(base)
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "<task-notification>done</task-notification>"}))
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertTrue((base / ".pair" / "idle-writer").exists())

    def test_the_first_prompt_of_a_fresh_restart_stays_with_the_agent(self):
        sys.path.insert(0, str(HERE))
        import pair
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        prompt = pair.FRESH_PROMPTS["impl"].format(decisions=".pair/decisions.md", stage="IMPL")
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": prompt, "session_id": WRITER_ID}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(stub.prompts(), [])
        self.assertEqual(journal(base), [])
        self.assertNotIn("PAIR MODE", r.stdout)
        self.assertIn("TASK STAGE:", r.stdout)
        # the new conversation is still recorded: a later `stage` resumes it
        cfg = json.loads((base / ".pair" / "config.json").read_text())
        self.assertEqual(cfg["claude_session"]["writer"], WRITER_ID)

    def test_starting_a_wait_ends_idle(self):
        base = make_base(self.base_dir, writer="claude")
        self.idle(base)
        self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "0.2")
        self.assertFalse((base / ".pair" / "idle-writer").exists())

    def test_session_start_while_idle_does_not_rearm(self):
        base = make_base(self.base_dir, writer="claude")
        self.idle(base)
        r = self.run_pair("session-start", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"hook_event_name": "SessionStart", "source": "clear"}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("PAIR MODE resumed after /clear", r.stdout)
        self.assertIn("idle", r.stdout)
        self.assertNotIn(" wait --base", r.stdout)
        self.assertTrue((base / ".pair" / "idle-writer").exists())

    def test_user_prompt_with_a_dead_waiter_hands_over_the_backlog(self):
        base = make_base(self.base_dir, writer="claude")
        self.queue(base, "first")
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "status?"}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("[pair#1 reviewer] first", r.stdout)
        self.assertIn("PAIR WAITER DOWN", r.stdout)


class InitBriefTests(PairTestCase):
    def init(self, writer="claude"):
        return self.run_pair("init", "--base", str(self.base_dir), "--writer", writer)

    def cfg(self):
        return json.loads((self.base_dir / ".pair/config.json").read_text())

    def test_init_creates_layout_and_prints_nothing(self):
        r = self.init("claude")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout, "")
        cfg = self.cfg()
        self.assertEqual(cfg["opencode"], {"session": None})
        self.assertEqual(cfg["roles"], {"writer": {"kind": "claude"},
                                        "reviewer": {"kind": "opencode",
                                                     "agent": "review"}})
        self.assertEqual(cfg["stage"], "plan")
        self.assertIsNone(cfg["opencode"]["session"])
        self.assertTrue((self.base_dir / ".pair/files").is_dir())
        self.assertEqual((self.base_dir / ".pair/bus.jsonl").read_text(), "")
        self.assertEqual(bus_state(self.base_dir), {"seq": 0, "read": {}, "held": {}})
        self.assertFalse((self.base_dir / ".pair/inbox").exists())
        hook = json.loads((self.base_dir / ".pair/claude-writer-settings.json").read_text())
        [entry] = hook["hooks"]["UserPromptSubmit"]
        self.assertIn(" user-prompt --base ", entry["hooks"][0]["command"])
        self.assertTrue(entry["hooks"][0]["command"].endswith("--role writer"))
        self.assertFalse((self.base_dir / ".pair/claude-reviewer-settings.json").exists())
        [post] = hook["hooks"]["PostToolUse"]
        self.assertIn(" guard --base ", post["hooks"][0]["command"])
        [stop] = hook["hooks"]["Stop"]
        self.assertIn(" guard --base ", stop["hooks"][0]["command"])
        [start] = hook["hooks"]["SessionStart"]
        self.assertEqual(start["matcher"], "clear")
        self.assertIn(" session-start --base ", start["hooks"][0]["command"])
        [edit] = hook["hooks"]["PreToolUse"]
        self.assertEqual(edit["matcher"], "Edit|Write|MultiEdit|NotebookEdit")
        self.assertIn(" edit-guard --base ", edit["hooks"][0]["command"])
        self.assertFalse((self.base_dir / ".pair/opencode-reviewer.json").exists())
        # the reviewer agent of the plan stage, on the OpenAI model and variant of MODELS
        overlay = json.loads((self.base_dir / ".opencode/opencode.json").read_text())
        self.assertEqual(overlay["agents"], {"review": {
            "description": "Read-only reviewer in task pair mode, plan stage", "mode": "all",
            "model": "openai/gpt-6.3-astra#medium",
            "permissions": [{"action": "edit", "resource": "*", "effect": "deny"}]}})
        self.assertEqual(overlay["plugins"], [(HERE / "pair-opencode-plugin").as_uri()])

    def test_opencode_writer_gets_a_claude_reviewer(self):
        self.init("opencode")
        self.assertEqual(self.cfg()["roles"], {"writer": {"kind": "opencode"},
                                               "reviewer": {"kind": "claude"}})

    def test_reinit_keeps_roles_clears_stale_waiter_and_drops_the_old_port(self):
        self.init("claude")
        cfg = self.cfg()
        # a config of OpenCode 1 recorded the port of its own server
        cfg["opencode"] = {"port": 4100, "session": "ses_old"}
        cfg["started_ms"] = 1
        (self.base_dir / ".pair/config.json").write_text(json.dumps(cfg))
        (self.base_dir / ".pair/waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.init("claude")
        self.assertEqual(r.returncode, 0, r.stderr)
        cfg = self.cfg()
        self.assertEqual(cfg["opencode"], {"session": None})
        self.assertNotIn("started_ms", cfg)
        self.assertFalse((self.base_dir / ".pair/waiter-writer.pid").exists())

    def test_reinit_with_the_other_writer_kind_is_refused(self):
        self.init("claude")
        r = self.init("opencode")
        self.assertEqual(r.returncode, 1)
        self.assertIn("claude writer", r.stderr)

    def test_init_inside_a_git_repo_excludes_pair_dir(self):
        subprocess.run(["git", "init", "-q", str(self.base_dir)], check=True)
        self.init("claude")
        self.init("claude")
        exclude = (self.base_dir / ".git/info/exclude").read_text()
        self.assertEqual(exclude.count("/.pair/"), 1)
        self.assertEqual(exclude.count("/.opencode/opencode.json"), 1)

    def test_init_refuses_to_overwrite_an_opencode_config_of_the_repository(self):
        subprocess.run(["git", "init", "-q", str(self.base_dir)], check=True)
        config = self.base_dir / ".opencode/opencode.json"
        config.parent.mkdir()
        config.write_text("{}\n")
        subprocess.run(["git", "-C", str(self.base_dir), "add", ".opencode/opencode.json"],
                       check=True)
        r = self.init("claude")
        self.assertEqual(r.returncode, 1)
        self.assertIn("is a file of the repository", r.stderr)
        self.assertEqual(config.read_text(), "{}\n")

    def test_briefs_have_no_apostrophe_and_name_protocol_and_commands(self):
        self.init("claude")
        base = str(self.base_dir.resolve())
        writer = self.run_pair("brief", "--base", base, "--role", "writer").stdout
        reviewer = self.run_pair("brief", "--base", base, "--role", "reviewer").stdout
        for text in (writer, reviewer):
            self.assertNotIn("'", text)
            self.assertIn(str(PAIR.parent.parent / "pair.md"), text)
        self.assertIn(f"send --base {base} --to reviewer --stdin", writer)
        self.assertIn(f"wait --base {base} --role writer", writer)
        self.assertIn("run_in_background", writer)
        self.assertNotIn("timeout_ms", writer)
        self.assertIn("READ-ONLY", reviewer)
        self.assertIn("A hard opinion question", writer)
        self.assertIn("liaison", writer)
        self.assertIn("send the writer DECISION: user asked", reviewer)
        self.assertNotIn(" wait --base", reviewer)

    def test_brief_then_and_reopen_make_a_first_prompt(self):
        self.init("opencode")
        r = self.run_pair("brief", "--base", str(self.base_dir), "--role", "writer",
                          "--reopen", "--then", "task plan")
        self.assertEqual(r.returncode, 0, r.stderr)
        text = r.stdout.strip()
        self.assertIn("This task was re-opened", text)
        self.assertTrue(text.endswith("Then do this: task plan"))

    def test_brief_refuses_shell_special_characters(self):
        self.init("claude")
        for bad in ('say "hi"', "cost $5", "run `x`", "a\\b"):
            r = self.run_pair("brief", "--base", str(self.base_dir), "--role", "writer", "--then", bad)
            self.assertEqual(r.returncode, 1, bad)

    def test_brief_refuses_a_path_with_an_apostrophe(self):
        odd = self.root / "it's"
        odd.mkdir()
        self.assertEqual(self.run_pair("init", "--base", str(odd), "--writer", "claude").returncode, 0)
        r = self.run_pair("brief", "--base", str(odd), "--role", "writer")
        self.assertEqual(r.returncode, 1)
        self.assertIn("shell-special", r.stderr)

# the reviewer profile of the plan stage: the OpenAI model and variant of MODELS
# the rules a reviewer session adds to its agent's when the agent has no ask rule
REVIEWER_RULES = [{"action": "artifact_publish", "resource": "*", "effect": "deny"},
                  {"action": "edit", "resource": "*", "effect": "deny"}]
PLAN_REVIEWER = {"agent": "review",
                 "model": {"providerID": "openai", "id": "gpt-6.3-astra", "variant": "medium"}}


class LaunchTests(PairTestCase):
    def setup_pair(self, writer):
        self.stub = self.serve_opencode()
        self.run_pair("init", "--base", str(self.base_dir), "--writer", writer)
        if writer == "opencode":
            # the launcher ran opencode-args, which recorded the writer session
            cfg = self.cfg()
            cfg["opencode_session"] = "ses_writer"
            self.write_cfg(cfg)
        reviewer = "opencode" if writer == "claude" else "claude"
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True, "splitForegroundShell": "zsh",
            "splitForeground": [reviewer, "--flag"]}]}]}}}))

    def cfg(self):
        return json.loads((self.base_dir / ".pair/config.json").read_text())

    def write_cfg(self, cfg):
        (self.base_dir / ".pair/config.json").write_text(json.dumps(cfg))

    def launch(self, *extra):
        return self.run_pair("launch", "--base", str(self.base_dir), "--session", "SID-1", *extra)

    def typed(self):
        return [c["stdin"] for c in self.agterm_calls() if c["argv"][:2] == ["session", "type"]]

    def test_opencode_reviewer_starts_on_a_session_created_first(self):
        self.setup_pair("claude")
        r = self.launch()
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.agterm_calls()
        self.assertEqual(calls[0]["argv"], ["session", "split", "on", "--target", "SID-1"])
        line, enter = self.typed()
        script = self.base_dir.resolve() / ".pair/reviewer-start.sh"
        self.assertEqual(line, f"sh {script}")
        self.assertEqual(enter, "\n")
        brief_file = self.base_dir.resolve() / ".pair/reviewer-brief.txt"
        # the brief goes in by the prompt route, before any peer message
        self.assertEqual(script.read_text(),
                         "#!/bin/sh\nexec opencode --auto --session ses_created1\n")
        for c in calls:
            if c["argv"][:2] == ["session", "type"]:
                self.assertEqual(c["argv"][2:], ["--stdin", "--target", "SID-1", "--pane", "right"])
        self.assertIn("you are the REVIEWER", brief_file.read_text())
        location = os.path.realpath(self.base_dir)
        # the overlay loads (the server's own watcher, never a reload of every location),
        # the session starts on the stage profile, then the pane, then the brief
        self.assertEqual(self.stub.calls(), [
            ("POST", "/api/session", {**PLAN_REVIEWER, "title": "pair reviewer",
                                      "permissions": REVIEWER_RULES,
                                      "location": {"directory": location}}),
            ("POST", "/api/session/ses_created1/prompt", {"text": brief_file.read_text()})])
        self.assertIn(("GET", "/api/agent", location), self.stub.locations)
        cfg = self.cfg()
        self.assertEqual((cfg["agterm_session"], cfg["opencode"]), ("SID-1", {"session": "ses_created1"}))
        self.assertEqual(json.loads(r.stdout)["opencode_session"], "ses_created1")
        self.assertNotIn("port", (script.read_text() + json.dumps(cfg)))

    def test_claude_reviewer_binds_the_recorded_opencode_writer_session(self):
        self.setup_pair("opencode")
        r = self.launch()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.typed()
        start = (self.base_dir / ".pair/reviewer-start.sh").read_text()
        self.assertIn("\nexec claude --dangerously-skip-permissions --disallowedTools Edit Write "
                      "NotebookEdit ", start)
        self.assertIn("--settings ", start)
        self.assertIn("claude-reviewer-settings.json", start)
        self.assertIn("reviewer-brief.txt", start)
        self.assertIn("READ-ONLY", (self.base_dir / ".pair/reviewer-brief.txt").read_text())
        self.assertEqual(self.stub.calls(), [])
        self.assertEqual(self.cfg()["opencode"]["session"], "ses_writer")

    def test_launch_with_a_new_provider_moves_the_opencode_writer_session(self):
        self.signed_in("google-ai-plan")
        self.setup_pair("opencode")
        r = self.launch("--provider", "google-opencode")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.stub.calls()[-1], ("POST", "/api/session/ses_writer/model",
                                                 {"model": GOOGLE_CARBON}))
        cfg = self.cfg()
        self.assertEqual((cfg["opencode_provider"], cfg["opencode_profile"]["model"]),
                         ("google", GOOGLE_CARBON))

    def test_claude_reviewer_without_a_recorded_writer_session_is_refused(self):
        self.setup_pair("opencode")
        cfg = self.cfg()
        del cfg["opencode_session"]
        self.write_cfg(cfg)
        r = self.launch()
        self.assertEqual(r.returncode, 1)
        self.assertIn("the OpenCode writer session is not recorded", r.stderr)
        self.assertEqual(self.typed(), [])

    def test_reopen_puts_catch_up_into_the_reviewer_brief(self):
        self.setup_pair("claude")
        self.assertEqual(self.launch("--reopen").returncode, 0)
        self.assertIn("This task was re-opened", (self.base_dir / ".pair/reviewer-brief.txt").read_text())

    def test_reopen_resumes_the_kept_reviewer_session_and_prompts_its_brief(self):
        self.setup_pair("claude")
        cfg = self.cfg()
        cfg["reviewer_resume"] = "ses_kept"
        self.write_cfg(cfg)
        r = self.launch("--reopen")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base_dir / ".pair/reviewer-start.sh").read_text(),
                         "#!/bin/sh\nexec opencode --auto --session ses_kept\n")
        self.assertEqual(self.stub.created, 0)
        # the kept session gets the reviewer's session rules too, so its subagents cannot edit
        self.assertIn(("PATCH", "/api/session/ses_kept", {"permissions": REVIEWER_RULES}),
                      self.stub.calls())
        brief = (self.base_dir / ".pair/reviewer-brief.txt").read_text()
        self.assertEqual(self.stub.calls()[-1],
                         ("POST", "/api/session/ses_kept/prompt", {"text": brief}))

    def test_reopen_with_a_kept_reviewer_refuses_another_provider(self):
        self.setup_pair("claude")
        cfg = self.cfg()
        cfg["reviewer_resume"] = "ses_kept"
        self.write_cfg(cfg)
        r = self.launch("--reopen", "--provider", "google-opencode")
        self.assertEqual(r.returncode, 1)
        self.assertEqual(r.stderr.strip(), "pair.py: this re-open keeps the reviewer session on "
                         "openai: re-open without --provider")
        self.assertEqual(self.cfg()["opencode_provider"], "openai")
        self.assertEqual(self.stub.calls(), [])
        # the same provider is no change
        self.assertEqual(self.launch("--reopen", "--provider", "openai").returncode, 0)

    def test_reopen_with_a_deleted_kept_session_starts_a_new_one(self):
        self.setup_pair("claude")
        cfg = self.cfg()
        cfg["reviewer_resume"] = "ses_kept"
        self.write_cfg(cfg)
        self.stub.gone.add("ses_kept")
        r = self.launch("--reopen")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("the kept reviewer session ses_kept no longer exists", r.stderr)
        self.assertEqual(self.cfg()["opencode"]["session"], "ses_created1")
        self.assertEqual((self.base_dir / ".pair/reviewer-start.sh").read_text(),
                         "#!/bin/sh\nexec opencode --auto --session ses_created1\n")

    def test_missing_reviewer_in_split_fails_with_timeout(self):
        self.setup_pair("claude")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True, "splitForegroundShell": "zsh"}]}]}}}))
        r = self.launch("--wait-seconds", "1")
        self.assertEqual(r.returncode, 1)
        self.assertIn("timed out waiting for the opencode reviewer", r.stderr)

    def test_garbled_line_is_retyped_into_the_idle_shell(self):
        self.setup_pair("claude")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True, "splitForegroundShell": "zsh"}]}]}}}))
        r = self.launch("--wait-seconds", "1")
        self.assertEqual(r.returncode, 1)
        lines = [t for t in self.typed() if t != "\n"]
        self.assertEqual(len(lines), 3)
        self.assertEqual(len(set(lines)), 1)

    def test_a_google_pair_starts_its_reviewer_on_gemini_neon(self):
        self.signed_in("google-ai-plan", "openai")
        self.stub = self.serve_opencode()
        r = self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude",
                          "--provider", "google-opencode")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True, "splitForegroundShell": "zsh",
            "splitForeground": ["opencode", "--flag"]}]}]}}}))
        overlay = json.loads((self.base_dir / ".opencode/opencode.json").read_text())
        self.assertEqual(overlay["agents"]["review"]["model"], "google-ai-plan/gemini-4-neon#high")
        r = self.launch()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.stub.calls()[-2], ("POST", "/api/session", {
            "agent": "review",
            "model": {"providerID": "google-ai-plan", "id": "gemini-4-neon", "variant": "high"},
            "title": "pair reviewer", "permissions": REVIEWER_RULES,
            "location": {"directory": os.path.realpath(self.base_dir)}}))
        self.assertEqual(self.stub.calls()[-1][1], "/api/session/ses_created1/prompt")
        self.assertEqual((self.base_dir / ".pair/reviewer-start.sh").read_text(),
                         "#!/bin/sh\nexec opencode --auto --session ses_created1\n")
        self.assertEqual(self.cfg()["opencode_provider"], "google")

    def test_a_google_pair_without_its_sign_in_stops_before_any_session(self):
        self.signed_in("openai")
        self.setup_pair("claude")
        r = self.launch("--provider", "google-opencode")
        self.assertEqual(r.returncode, 1)
        self.assertEqual(r.stderr.strip(), "pair.py: OpenCode is not signed in to google-ai-plan: "
                         "run opencode auth login google-ai-plan, then start the task again")
        self.assertEqual(self.stub.created, 0)
        self.assertEqual(self.typed(), [])

    def test_a_google_init_without_its_sign_in_writes_nothing(self):
        self.signed_in("openai")
        r = self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude",
                          "--provider", "google-opencode")
        self.assertEqual(r.returncode, 1)
        # one line, and no pair for the launcher to open a writer on
        self.assertEqual(r.stderr, "pair.py: OpenCode is not signed in to google-ai-plan: "
                         "run opencode auth login google-ai-plan, then start the task again\n")
        self.assertFalse((self.base_dir / ".pair").exists())
        self.assertFalse((self.base_dir / ".opencode").exists())

    def test_an_openai_pair_never_checks_a_sign_in(self):
        self.signed_in()
        self.setup_pair("claude")
        self.assertEqual(self.launch().returncode, 0)
        self.assertFalse((self.root / "auth.log").exists())
        self.assertEqual(self.cfg()["opencode_provider"], "openai")

    def test_a_failed_thread_session_delete_never_fails_the_launch(self):
        self.setup_pair("claude")
        tdir = self.base_dir / ".pair/threads/t1"
        tdir.mkdir(parents=True)
        (tdir / "meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "closed",
            "reviewer_session": "ses_t1", "pair_session": "ses_old", "created_ms": 1}))
        self.stub.fail_deletes.add("ses_t1")
        r = self.launch()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("could not delete the session of thread t1", r.stderr)
        self.assertEqual(self.cfg()["opencode"]["session"], "ses_created1")
        self.assertNotIn("session_deleted", json.loads((tdir / "meta.json").read_text()))

    def test_opencode_reviewer_without_its_agent_fails_before_any_session(self):
        self.setup_pair("claude")
        self.stub.agents = [{"id": "main", "name": "main"}, {"id": "explore", "name": "review"}]
        r = self.launch("--wait-seconds", "0.5")
        self.assertEqual(r.returncode, 1)
        self.assertIn("timed out waiting for the review agent of ", r.stderr)
        self.assertEqual(self.stub.created, 0)
        self.assertEqual(self.typed(), [])


GOOGLE_NEON = {"providerID": "google-ai-plan", "id": "gemini-4-neon", "variant": "high"}
GOOGLE_CARBON = {"providerID": "google-ai-plan", "id": "gemini-4-carbon", "variant": "high"}


class OverlayTests(PairTestCase):
    """The task's OpenCode config: written and removed only as a plain file of the base."""

    def init(self):
        return self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")

    def test_a_symlinked_opencode_folder_is_refused(self):
        elsewhere = self.root / "elsewhere"
        elsewhere.mkdir()
        (self.base_dir / ".opencode").symlink_to(elsewhere)
        r = self.init()
        self.assertEqual(r.returncode, 1)
        self.assertIn(".opencode is a symbolic link", r.stderr)
        self.assertEqual(list(elsewhere.iterdir()), [])

    def test_a_symlinked_config_is_refused_and_its_target_kept(self):
        target = self.root / "user-config.json"
        target.write_text("{}\n")
        (self.base_dir / ".opencode").mkdir()
        (self.base_dir / ".opencode/opencode.json").symlink_to(target)
        r = self.init()
        self.assertEqual(r.returncode, 1)
        self.assertIn("opencode.json is a symbolic link", r.stderr)
        self.assertEqual(target.read_text(), "{}\n")
        r = self.run_pair("end", "--base", str(self.base_dir))
        self.assertEqual(r.returncode, 1)
        self.assertTrue(target.exists())

    def test_a_config_pair_mode_did_not_write_is_never_overwritten(self):
        config = self.base_dir / ".opencode/opencode.json"
        config.parent.mkdir()
        config.write_text('{"agents": {"mine": {}}}\n')
        r = self.init()
        self.assertEqual(r.returncode, 1)
        self.assertIn("pair mode did not write", r.stderr)
        self.assertEqual(config.read_text(), '{"agents": {"mine": {}}}\n')
        self.assertEqual(json.loads(self.run_pair("end", "--base", str(self.base_dir)).stdout),
                         {"scorecard_archived": None, "overlay_removed": False})
        self.assertTrue(config.exists())

    def test_end_removes_the_overlay_and_its_empty_folder(self):
        self.assertEqual(self.init().returncode, 0)
        # a second write replaces the file pair mode wrote
        self.assertEqual(self.init().returncode, 0)
        self.assertEqual(sorted(p.name for p in (self.base_dir / ".opencode").iterdir()),
                         ["opencode.json"])
        r = self.run_pair("end", "--base", str(self.base_dir))
        self.assertEqual(json.loads(r.stdout), {"scorecard_archived": None, "overlay_removed": True})
        self.assertFalse((self.base_dir / ".opencode").exists())

    def test_end_keeps_the_folder_when_it_holds_other_files(self):
        self.init()
        (self.base_dir / ".opencode/notes.md").write_text("x\n")
        self.run_pair("end", "--base", str(self.base_dir))
        self.assertEqual([p.name for p in (self.base_dir / ".opencode").iterdir()], ["notes.md"])


class ProviderTests(PairTestCase):
    """Pair with OpenAI or pair with Google: one provider per task."""

    def single(self):
        return json.loads((self.base_dir / ".task-stage").read_text())

    def opencode_args(self, *extra):
        return self.run_pair("opencode-args", "--base", str(self.base_dir), *extra)

    def test_the_profile_of_each_provider_stage_and_role(self):
        sys.path.insert(0, str(HERE))
        import pair
        openai_plan = {"providerID": "openai", "id": "gpt-6.3-astra", "variant": "medium"}
        openai_impl = {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"}
        cases = (("openai", "plan", "writer", "planning", openai_plan),
                 ("openai", "plan", "reviewer", "review", openai_plan),
                 ("openai", "impl", "writer", "main", openai_impl),
                 ("openai", "impl", "reviewer", "review", openai_impl),
                 ("google", "plan", "writer", "planning", GOOGLE_CARBON),
                 ("google", "plan", "reviewer", "review", GOOGLE_NEON),
                 ("google", "impl", "writer", "main", GOOGLE_NEON),
                 ("google", "impl", "reviewer", "review", GOOGLE_NEON))
        for provider, stage, role, agent, model in cases:
            with self.subTest(provider=provider, stage=stage, role=role):
                got = pair.profile(stage, role, provider)
                self.assertEqual((got["agent"], got["model"]), (agent, model))
        self.assertEqual(pair.profile("plan", "writer"), pair.profile("plan", "writer", "openai"))
        overlay = pair.profile("plan", "reviewer", "google")["overlay"]["agents"]["review"]
        self.assertEqual(overlay["model"], "google-ai-plan/gemini-4-neon#high")

    def test_an_unknown_provider_fails_with_one_line(self):
        for argv in (("init", "--base", str(self.base_dir), "--writer", "claude"),
                     ("opencode-args", "--base", str(self.base_dir))):
            with self.subTest(command=argv[0]):
                r = self.run_pair(*argv, "--provider", "anthropic")
                self.assertEqual(r.returncode, 1)
                self.assertEqual(r.stderr.strip(),
                                 "pair.py: unknown provider anthropic: use openai, google, "
                                 "claude or google-opencode")
        self.assertFalse((self.base_dir / ".pair").exists())
        self.assertFalse((self.base_dir / ".task-stage").exists())

    def test_a_google_session_keeps_its_provider_through_resume_and_stage_switch(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        location = {"directory": os.path.realpath(self.base_dir)}
        r = self.opencode_args("--provider", "google-opencode")
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "--session ses_created1"), r.stderr)
        # the provider-follow plugin is checked at the location, once, before the session
        self.assertEqual(stub.api_calls(), [("GET", "/api/plugin", None), ("POST", "/api/session", {
            "agent": "planning", "model": GOOGLE_CARBON, "location": location})])
        self.assertIn(("GET", "/api/plugin", location["directory"]), stub.locations)
        self.assertEqual(self.single()["opencode_provider"], "google")
        # no flag: the stored provider, never a silent switch to OpenAI
        self.assertEqual(self.opencode_args().stdout.strip(), "--session ses_created1")
        self.assertEqual(stub.calls(), [stub.calls()[0]])
        rec = self.single()
        rec["stage"] = "impl"
        (self.base_dir / ".task-stage").write_text(json.dumps(rec))
        self.assertEqual(self.opencode_args().stdout.strip(), "--session ses_created1")
        self.assertEqual(stub.calls()[1:], [
            ("POST", "/api/session/ses_created1/agent", {"agent": "main"}),
            ("POST", "/api/session/ses_created1/model", {"model": GOOGLE_NEON})])
        self.assertEqual(self.single()["opencode_provider"], "google")

    def test_an_explicit_provider_switches_the_recorded_session(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        self.assertEqual(self.opencode_args().returncode, 0)
        self.assertNotIn("opencode_provider", self.single())
        self.assertEqual(self.opencode_args("--provider", "google-opencode").stdout.strip(),
                         "--session ses_created1")
        self.assertEqual(stub.calls()[-1],
                         ("POST", "/api/session/ses_created1/model", {"model": GOOGLE_CARBON}))

    def test_reinit_and_a_stage_change_keep_the_google_pair(self):
        self.signed_in("google-ai-plan")
        self.serve_opencode()
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude",
                      "--provider", "google-opencode")
        r = self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")
        self.assertEqual(r.returncode, 0, r.stderr)
        cfg = json.loads((self.base_dir / ".pair/config.json").read_text())
        self.assertEqual(cfg["opencode_provider"], "google")
        cfg["stage"] = "impl"
        (self.base_dir / ".pair/config.json").write_text(json.dumps(cfg))
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")
        overlay = json.loads((self.base_dir / ".opencode/opencode.json").read_text())
        self.assertEqual(overlay["agents"]["review"]["model"], "google-ai-plan/gemini-4-neon#high")

    def test_a_single_google_session_turned_into_a_pair_keeps_google(self):
        self.signed_in("google-ai-plan")
        self.serve_opencode()
        (self.base_dir / ".task-stage").write_text(json.dumps({"opencode_provider": "google"}))
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")
        cfg = json.loads((self.base_dir / ".pair/config.json").read_text())
        self.assertEqual(cfg["opencode_provider"], "google")

    def test_a_single_session_beside_a_google_pair_runs_on_google(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude",
                      "--provider", "google-opencode")
        r = self.opencode_args("--single")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(stub.api_calls()[-1:], [("POST", "/api/session", {
            "agent": "planning", "model": GOOGLE_CARBON,
            "location": {"directory": os.path.realpath(self.base_dir)}})])
        self.assertEqual(self.single()["opencode_provider"], "google")

    def test_a_google_impl_writer_session_starts_on_gemini_neon(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.opencode_args("--provider", "google-opencode")
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "--session ses_created1"), r.stderr)
        self.assertEqual(stub.api_calls(), [("GET", "/api/plugin", None), ("POST", "/api/session", {
            "agent": "main", "model": GOOGLE_NEON,
            "location": {"directory": os.path.realpath(self.base_dir)}})])

    def test_the_google_profiles_come_from_the_shared_table(self):
        sys.path.insert(0, str(HERE))
        import pair
        table = self.root / "provider-models.json"
        table.write_text(json.dumps({"openai": {"providerID": "openai", "inherit": True},
                                     "google": {"providerID": "google-ai-plan", "agents": {
                                         "planning": "google-ai-plan/p1#low",
                                         "main": "google-ai-plan/m1",
                                         "review": "google-ai-plan/r1#high"}}}))
        with unittest.mock.patch.dict(os.environ, {"PAIR_PROVIDER_MODELS": str(table)}):
            pair.provider_table.cache_clear()
            try:
                self.assertEqual(pair.profile("plan", "writer", "google")["model"],
                                 {"providerID": "google-ai-plan", "id": "p1", "variant": "low"})
                self.assertEqual(pair.profile("impl", "writer", "google")["model"],
                                 {"providerID": "google-ai-plan", "id": "m1"})
                self.assertEqual(pair.profile("impl", "reviewer", "google")["model"]["id"], "r1")
                # OpenAI never reads the table
                self.assertEqual(pair.profile("impl", "writer", "openai")["model"]["id"],
                                 "gpt-6.1-sol")
                # no small_model in the table: none in the overlay
                self.assertNotIn("small_model", pair.profile("impl", "reviewer", "google")["overlay"])
            finally:
                pair.provider_table.cache_clear()

    def test_the_repository_table_gives_the_google_role_models(self):
        sys.path.insert(0, str(HERE))
        import pair
        pair.provider_table.cache_clear()
        self.assertEqual(pair.opencode_model("google", "plan", "writer"),
                         {"model": "google-ai-plan/gemini-4-carbon", "variant": "high"})
        self.assertEqual(pair.opencode_model("google", "impl", "writer"),
                         {"model": "google-ai-plan/gemini-4-neon", "variant": "high"})
        for stage in ("plan", "impl"):
            self.assertEqual(pair.opencode_model("google", stage, "reviewer"),
                             {"model": "google-ai-plan/gemini-4-neon", "variant": "high"})
        # the titles of a Google pair stay on Google; OpenAI keeps the user's own
        self.assertEqual(pair.profile("impl", "reviewer", "google")["overlay"]["small_model"],
                         "google-ai-plan/gemini-3.5-flash-lite#low")
        self.assertNotIn("small_model", pair.profile("impl", "reviewer", "openai")["overlay"])

    def test_a_missing_table_stops_google_and_leaves_openai_alone(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        self.env["PAIR_PROVIDER_MODELS"] = str(self.root / "missing.json")
        r = self.opencode_args("--single", "--provider", "google-opencode")
        self.assertEqual(r.returncode, 1)
        self.assertIn("cannot read the OpenCode provider models", r.stderr)
        self.assertEqual(stub.created, 0)
        self.assertEqual(self.opencode_args("--single", "--provider", "openai").returncode, 0)

    def test_a_google_thread_runs_the_google_reviewer_profile(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        cfg = json.loads((base / ".pair/config.json").read_text())
        cfg["opencode_provider"] = "google"
        (base / ".pair/config.json").write_text(json.dumps(cfg))
        r = self.run_pair("thread", "open", "--base", str(base), "--topic", "retry",
                          "--files", "a.go", "--stdin", stdin="PROPOSAL: add a retry")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(stub.calls()[0][2]["model"], GOOGLE_NEON)


    # provider-follow (I1): a session on a provider with its own models needs the plugin
    NO_FOLLOW = ("pair.py: the OpenCode plugin provider-follow is not loaded at {}, so the "
                 "subagents of a google-ai-plan session would run on another provider: run "
                 "harness/opencode/install.sh, then start the task again")

    def without_follow(self, stub, state=None):
        self.env["PAIR_PROVIDER_FOLLOW_SETTLE_SECONDS"] = "0.3"
        stub.plugins = ([{"id": "opencode.agent", "state": {"status": "active"}}]
                        + ([{"id": "provider-follow", "state": state}] if state else []))

    def test_a_google_pair_without_provider_follow_stops_before_anything_is_written(self):
        self.signed_in("google-ai-plan")
        for state in (None, {"status": "failed", "error": "x"}):
            stub = self.serve_opencode()
            self.without_follow(stub, state)
            r = self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude",
                              "--provider", "google-opencode")
            self.assertEqual(r.returncode, 1)
            self.assertEqual(r.stderr.strip(),
                             self.NO_FOLLOW.format(os.path.realpath(self.base_dir)))
            self.assertFalse((self.base_dir / ".pair").exists())
            self.assertFalse((self.base_dir / ".opencode").exists())
            self.assertEqual(stub.calls(), [])

    def test_a_google_session_without_provider_follow_is_not_created(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        self.without_follow(stub)
        r = self.opencode_args("--provider", "google-opencode")
        self.assertEqual(r.returncode, 1)
        self.assertEqual(r.stderr.strip(), self.NO_FOLLOW.format(os.path.realpath(self.base_dir)))
        self.assertEqual(stub.calls(), [])

    def test_a_recorded_session_is_not_switched_to_google_without_provider_follow(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        self.assertEqual(self.opencode_args().returncode, 0)
        self.without_follow(stub)
        r = self.opencode_args("--provider", "google-opencode")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertEqual([c for c in stub.calls() if c[1] != "/api/session"], [])

    def test_a_cold_location_is_waited_for_before_provider_follow_is_judged(self):
        self.signed_in("google-ai-plan")
        stub = self.serve_opencode()
        stub.cold_plugin_reads = 2
        r = self.opencode_args("--provider", "google-opencode")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([c[1] for c in stub.api_calls()],
                         ["/api/plugin", "/api/plugin", "/api/plugin", "/api/session"])

    def test_openai_never_needs_provider_follow(self):
        stub = self.serve_opencode()
        self.without_follow(stub)
        self.env["PAIR_PROVIDER_MODELS"] = str(self.root / "missing.json")
        self.assertEqual(self.run_pair("init", "--base", str(self.base_dir), "--writer",
                                       "claude").returncode, 0)
        r = self.opencode_args("--single")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertNotIn("/api/plugin", [c[1] for c in stub.requests])

    # the single session beside a live pair (I2): pair.py records it where the pair pane
    # plugin looks, and the plugin leaves it alone
    @unittest.skipUnless(shutil.which("node"), "node is not installed")
    def test_the_pair_pane_plugin_leaves_the_single_session_beside_a_pair_alone(self):
        self.serve_opencode()
        self.assertEqual(self.run_pair("init", "--base", str(self.base_dir), "--writer",
                                       "claude").returncode, 0)
        cfg = json.loads((self.base_dir / ".pair/config.json").read_text())
        cfg["opencode"]["session"] = "ses_pair"
        (self.base_dir / ".pair/config.json").write_text(json.dumps(cfg))
        r = self.opencode_args("--single")
        self.assertEqual(r.returncode, 0, r.stderr)
        single = r.stdout.strip().removeprefix("--session ")
        self.assertEqual(self.single()["opencode_session"], single)
        self.assertEqual(json.loads((self.base_dir / ".pair/config.json").read_text())
                         ["opencode"]["session"], "ses_pair")
        plugin = HERE / "pair-opencode-plugin"
        script = (
            f"import {{ forwardText }} from {json.dumps((plugin / 'server.js').as_uri())}\n"
            f"import {{ shouldReturn }} from {json.dumps((plugin / 'tui.js').as_uri())}\n"
            f"import {{ singleSession }} from {json.dumps((plugin / 'pair-config.js').as_uri())}\n"
            "const [dir, single] = process.argv.slice(1)\n"
            "const get = async () => ({ location: { directory: dir } })\n"
            "const run = (id) => forwardText({ directory: dir, sessionID: id, prompt: { text: 'hi' }, get })\n"
            "const route = (id) => shouldReturn({ type: 'session', sessionID: id }, 'ses_pair', () => null, singleSession(dir))\n"
            "console.log(JSON.stringify([await run(single), await run('ses_stray'), route(single), route('ses_stray')]))\n")
        out = subprocess.run(["node", "--input-type=module", "-e", script,
                              os.path.realpath(self.base_dir), single],
                             capture_output=True, text=True, timeout=30)
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(json.loads(out.stdout),
                         [None, {"pair": "ses_pair", "text": "hi"}, False, True])


class OpencodeRunTests(PairTestCase):
    """`opencode-run`: the first prompt goes through the server, then the terminal opens
    with `--session` alone, so it never picks its own agent for that prompt."""

    def setUp(self):
        super().setUp()
        self.stub = self.serve_opencode()
        self.location = os.path.realpath(self.base_dir)
        self.stub.sessions["ses_w"] = {"id": "ses_w", "agent": "planning",
                                       "location": {"directory": self.location}}
        self.stub.agents.append({"id": "planning", "name": "planning"})
        bin_dir = self.root / "run-bin"
        bin_dir.mkdir()
        tool = bin_dir / "opencode"
        tool.write_text(f"#!/bin/sh\n{{ pwd -P; echo \"$*\"; }} > {self.root / 'exec.log'}\n")
        tool.chmod(tool.stat().st_mode | stat.S_IEXEC)
        self.env["PATH"] = f"{bin_dir}{os.pathsep}{os.environ['PATH']}"
        self.env["PAIR_OPENCODE_LOAD_SECONDS"] = "1"

    def run_opencode(self, *extra, stdin="\n"):
        # the pane may start in a link to the folder: the terminal opens the real one
        link = self.root / "link"
        link.symlink_to(self.base_dir)
        return self.run_pair("opencode-run", "--session", "ses_w", *extra, cwd=link,
                             stdin=stdin)

    def assert_kept_on_the_pane(self, r, error):
        """A failure before the terminal: exit 1, the error and an Enter prompt on the pane
        (agterm closes the session when the command exits), nothing sent, nothing opened."""
        self.assertEqual(r.returncode, 1)
        self.assertIn(error, r.stderr)
        self.assertIn("Press Enter to close this pane", r.stderr)
        self.assertEqual([q for q in self.stub.requests
                          if q[0] == "POST" and q[1].endswith(("/prompt", "/command"))
                          and not self.stub.fail_prompts], [])
        self.assertFalse((self.root / "exec.log").exists())

    def opened(self):
        return (self.root / "exec.log").read_text().splitlines()

    def test_a_text_prompt_goes_through_the_server_and_the_terminal_gets_no_prompt(self):
        r = self.run_opencode("--prompt", "task plan")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.stub.prompts(), [{"text": "task plan"}])
        self.assertIn(("GET", "/api/agent", self.location), self.stub.locations)
        self.assertEqual(self.opened(), [self.location, "--auto --session ses_w"])

    def test_a_slash_prompt_runs_its_command_once_the_server_lists_it(self):
        r = self.run_opencode("--prompt", "/task plan the thing")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn(("POST", "/api/session/ses_w/command", {"name": "task", "text": "plan the thing"}),
                      self.stub.requests)
        self.assertEqual(self.stub.prompts(), [])
        self.assertEqual(self.opened(), [self.location, "--auto --session ses_w"])

    def test_no_prompt_opens_the_session(self):
        r = self.run_opencode()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.stub.prompts(), [])
        self.assertEqual(self.opened(), [self.location, "--auto --session ses_w"])

    def test_an_agent_the_location_never_lists_stays_on_the_pane(self):
        self.stub.agents = [a for a in self.stub.agents if a["id"] != "planning"]
        r = self.run_opencode("--prompt", "task plan")
        self.assert_kept_on_the_pane(r, "planning agent")
        self.assertIn("waiting for OpenCode to load the planning agent", r.stderr)

    def test_an_unknown_command_stays_on_the_pane(self):
        r = self.run_opencode("--prompt", "/nope x")
        self.assert_kept_on_the_pane(r, "/nope command")

    def test_a_prompt_the_server_does_not_take_stays_on_the_pane(self):
        self.stub.fail_prompts = True
        self.env["PAIR_CONFIRM_SECONDS"] = "0.5"
        r = self.run_opencode("--prompt", "task plan")
        self.assert_kept_on_the_pane(r, "did not take the prompt")

    def test_a_subagent_mode_agent_stays_on_the_pane(self):
        self.stub.agents = [{"id": "planning", "name": "planning", "mode": "subagent"}]
        r = self.run_opencode("--prompt", "task plan")
        self.assert_kept_on_the_pane(r, "not a visible primary agent")

    def test_a_missing_opencode_binary_starts_no_turn(self):
        bin_dir = self.root / "no-opencode-bin"
        bin_dir.mkdir()
        (bin_dir / "python3").symlink_to(sys.executable)
        self.env["PATH"] = str(bin_dir)
        r = self.run_opencode("--prompt", "task plan")
        self.assert_kept_on_the_pane(r, "opencode is not on PATH")

    def test_a_command_whose_reply_is_lost_counts_once_the_session_stores_it(self):
        self.stub.fail_commands = True
        self.env["PAIR_CONFIRM_SECONDS"] = "1"
        r = self.run_opencode("--prompt", "/task plan")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.opened(), [self.location, "--auto --session ses_w"])

    def test_a_running_turn_does_not_count_as_a_lost_command(self):
        # the session already runs a turn, and the command never arrived
        self.stub.drop_commands = True
        self.stub.messages["ses_w"] = [{"id": "msg_1", "type": "user", "text": "earlier"}]
        self.stub.active = {"ses_w": {"type": "running"}}
        self.env["PAIR_CONFIRM_SECONDS"] = "1"
        r = self.run_opencode("--prompt", "/task plan")
        self.assertEqual(r.returncode, 1)
        self.assertIn("did not run /task", r.stderr)
        self.assertIn("Press Enter to close this pane", r.stderr)
        self.assertFalse((self.root / "exec.log").exists())

    def test_a_reply_that_is_not_json_stays_on_the_pane(self):
        self.stub.garbled_sessions = True
        r = self.run_opencode("--prompt", "task plan")
        self.assert_kept_on_the_pane(r, "pair.py: ")
        self.assertNotIn("Traceback", r.stderr)

    def test_a_path_prompt_goes_as_text(self):
        r = self.run_opencode("--prompt", "/tmp/notes.md read it")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.stub.prompts(), [{"text": "/tmp/notes.md read it"}])

    def test_a_bad_wait_in_the_environment_keeps_the_default(self):
        self.env["PAIR_OPENCODE_LOAD_SECONDS"] = "soon"
        r = self.run_opencode()
        self.assertEqual(r.returncode, 0, r.stderr)


class ReviewFixTests(PairTestCase):
    def test_send_while_claude_handles_a_batch_queues_without_blocked(self):
        base = make_base(self.base_dir, writer="claude")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="a")
        self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "5")
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="b")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout), {"sent": json.loads(r.stdout)["sent"],
                                                "delivered": False, "queued": True})
        self.assertFalse(any(c["argv"][:2] == ["session", "status"] for c in self.agterm_calls()))

    def test_flush_delivers_a_stranded_opencode_backlog(self):
        base = make_base(self.base_dir, writer="claude")
        self.assertEqual(self.run_pair("send", "--base", str(base), "--to", "reviewer",
                                       "--stdin", stdin="stranded").returncode, 1)
        stub = self.serve_opencode()
        r = self.run_pair("flush", "--base", str(base), "--to", "reviewer")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([p["text"] for p in stub.prompts()], ["[pair#1 writer] stranded"])

    def test_launch_delivers_the_opencode_backlog(self):
        stub = self.serve_opencode()
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")
        self.run_pair("send", "--base", str(self.base_dir), "--to", "reviewer", "--stdin", stdin="queued before launch")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True, "splitForegroundShell": "zsh",
            "splitForeground": ["opencode"]}]}]}}}))
        r = self.run_pair("launch", "--base", str(self.base_dir), "--session", "SID-1", "--reopen")
        self.assertEqual(r.returncode, 0, r.stderr)
        # the brief is the reviewer's first prompt; the backlog comes after it
        brief = (self.base_dir / ".pair/reviewer-brief.txt").read_text()
        self.assertEqual(stub.prompts(), [{"text": brief},
                                          {"text": "[pair#1 writer] queued before launch"}])
        self.assertEqual([path for _m, path, _b in stub.calls()][-2:],
                         ["/api/session/ses_created1/prompt"] * 2)

class ExistingSessionTests(PairTestCase):
    def tree_with(self, **node):
        node.setdefault("id", "OLD-1")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [node]}]}}}))

    def inspect(self, field, base=None):
        args = ["inspect", "--session", "OLD-1", "--get", field]
        if base:
            args += ["--base", str(base)]
        return self.run_pair(*args)

    def test_inspect_reports_writer_kind_from_the_left_pane(self):
        self.tree_with(foreground=["claude", "--dangerously-skip-permissions"])
        self.assertEqual(self.inspect("writer").stdout.strip(), "claude")
        self.tree_with(foreground=["opencode", "--auto"])
        self.assertEqual(self.inspect("writer").stdout.strip(), "opencode")
        self.tree_with(foregroundShell="zsh")
        self.assertEqual(self.inspect("writer").stdout.strip(), "none")

    def test_inspect_reports_agent_status(self):
        self.tree_with(foreground=["claude"], status="active")
        self.assertEqual(self.inspect("status").stdout.strip(), "active")
        self.tree_with(foreground=["claude"])
        self.assertEqual(self.inspect("status").stdout.strip(), "idle")

    def test_inspect_paired_only_when_the_split_runs_the_reviewer(self):
        make_base(self.base_dir, writer="claude")
        self.tree_with(foreground=["claude"], hasSplit=True, splitForeground=["opencode", "--auto"])
        self.assertEqual(self.inspect("paired", self.base_dir).stdout.strip(), "1")
        self.tree_with(foreground=["claude"], hasSplit=True, splitForegroundShell="zsh")
        self.assertEqual(self.inspect("paired", self.base_dir).stdout.strip(), "0")
        self.tree_with(foreground=["claude"])
        self.assertEqual(self.inspect("paired", self.root / "no-pair-here").stdout.strip(), "0")

    def respawn(self, env_session):
        env = dict(self.env)
        env["AGTERM_SESSION_ID"] = env_session
        self.env = env
        return self.run_pair("respawn", "--old", "OLD-1", "--name", "T-1 thing",
                             "--cwd", str(self.base_dir), "--command", "zsh -lc 'claude --continue'")

    def test_respawn_creates_after_the_old_session_then_closes_it(self):
        self.tree_with()
        r = self.respawn("SOMEONE-ELSE")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout.strip(), "11111111-2222-3333-4444-555555555555")
        argvs = [c["argv"] for c in self.agterm_calls()]
        self.assertIn(["session", "new", "--cwd", str(self.base_dir), "--name", "T-1 thing",
                       "--after", "OLD-1", "--no-select", "--command",
                       "zsh -lc 'claude --continue'"], argvs)
        self.assertIn(["session", "close", "--target", "OLD-1"], argvs)
        self.assertFalse([a for a in argvs if a[:2] == ["session", "tint"]])

    def test_respawn_is_refused_while_a_companion_is_open(self):
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [
            {"id": "OLD-1"}, {"id": "C-1", "name": "test core T-1", "parent": "OLD-1"}]}]}}}))
        r = self.respawn("SOMEONE-ELSE")
        self.assertEqual(r.returncode, 5, r.stderr)
        self.assertIn("test core T-1", r.stderr)
        argvs = [c["argv"] for c in self.agterm_calls()]
        self.assertFalse([a for a in argvs if a[:2] in (["session", "new"], ["session", "close"])])

    def test_respawn_keeps_the_old_session_tint(self):
        self.tree_with(tint="purple", tintOn=["icon"])
        r = self.respawn("SOMEONE-ELSE")
        self.assertEqual(r.returncode, 0, r.stderr)
        argvs = [c["argv"] for c in self.agterm_calls()]
        self.assertIn(["session", "tint", "purple", "--target", "11111111-2222-3333-4444-555555555555"], argvs)

    def test_respawn_from_inside_the_old_session_closes_it_later(self):
        self.tree_with()
        r = self.respawn("OLD-1")
        self.assertEqual(r.returncode, 0, r.stderr)
        argvs = [c["argv"] for c in self.agterm_calls()]
        self.assertNotIn(["session", "close", "--target", "OLD-1"], argvs)
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if ["session", "close", "--target", "OLD-1"] in [c["argv"] for c in self.agterm_calls()]:
                break
            time.sleep(0.2)
        else:
            self.fail("the delayed close never ran")

    def test_launch_binds_the_continued_opencode_writer_session(self):
        stub = self.serve_opencode()
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "opencode")
        path = self.base_dir / ".pair/config.json"
        cfg = json.loads(path.read_text())
        # opencode-args resumed this session for the writer and recorded it
        cfg["opencode_session"] = "ses_continued"
        path.write_text(json.dumps(cfg))
        self.tree_with(id="SID-1", hasSplit=True, splitForegroundShell="zsh", splitForeground=["claude"])
        r = self.run_pair("launch", "--base", str(self.base_dir), "--session", "SID-1")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(path.read_text())["opencode"]["session"], "ses_continued")
        self.assertEqual(stub.created, 0)

class ThreadTests(PairTestCase):
    """One decision per thread: a reviewer thread session and a writer fork."""

    def setUp(self):
        super().setUp()
        self.stub = self.serve_opencode()
        self.base = make_base(self.base_dir, writer="claude")

    def open_thread(self, files="svc/a.go", body="PROPOSAL: add a retry", topic="retry"):
        return self.run_pair("thread", "open", "--base", str(self.base), "--topic", topic,
                             "--files", files, "--stdin", stdin=body)

    def reply(self, tid, body, key=None):
        """Send as the thread's reviewer thread session, with the key from its first prompt."""
        if key is None:
            first = next(p["text"] for p in self.stub.prompts()
                         if p["text"].startswith(f"PAIR THREAD {tid}:"))
            key = re.search(r"--key (\S+)", first).group(1)
        return self.run_pair("thread", "send", "--base", str(self.base), "--id", tid,
                             "--key", key, "--to", "writer", "--stdin", stdin=body)

    def meta(self, tid):
        return json.loads((self.base / ".pair/threads" / tid / "meta.json").read_text())

    def test_a_thread_session_only_adds_restrictions_to_its_agent(self):
        # the shape of OpenCode 2.5.1's defaults plus a user's own rules
        agent_rules = [{"action": "*", "resource": "*", "effect": "allow"},
                       {"action": "read", "resource": "*.env", "effect": "deny"},
                       {"action": "read", "resource": "*.env.*", "effect": "ask"},
                       {"action": "read", "resource": "*.env.example", "effect": "allow"},
                       {"action": "external_directory", "resource": "*", "effect": "deny"}]
        self.stub.agents = [{"id": "main", "name": "main"},
                            {"id": "review", "name": "review", "permissions": agent_rules}]
        r = self.open_thread()
        self.assertEqual(r.returncode, 0, r.stderr)
        added = self.stub.calls()[0][2]["permissions"]
        # no allow at all: a session's rules come last and the last match wins
        self.assertEqual(added, [
            {"action": "read", "resource": "*.env.*", "effect": "deny"}, *REVIEWER_RULES])

        def effect(action, resource):
            matching = [rule for rule in agent_rules + added
                        if fnmatch.fnmatchcase(action, rule["action"])
                        and fnmatch.fnmatchcase(resource, rule["resource"])]
            return matching[-1]["effect"] if matching else "ask"

        self.assertEqual(effect("read", "app/.env"), "deny")
        self.assertEqual(effect("read", "app/.env.local"), "deny")
        self.assertEqual(effect("external_directory", "/elsewhere"), "deny")
        self.assertEqual(effect("edit", "a.go"), "deny")
        self.assertEqual(effect("read", "a.go"), "allow")

    def test_a_thread_of_an_agent_the_server_does_not_list_fails_closed(self):
        self.stub.agents = [{"id": "main", "name": "main"}]
        self.env["PAIR_THREAD_AGENT_SECONDS"] = "0.5"
        r = self.open_thread()
        self.assertEqual(r.returncode, 1)
        self.assertIn("lists no agent review", r.stderr)
        self.assertEqual(self.stub.created, 0)
        # it waits for the folder; it never reloads every location of the server
        self.assertNotIn(("POST", "/api/location/reload", None), self.stub.calls())
        self.assertFalse((self.base / ".pair/threads/t1").exists())

    def test_open_creates_an_archived_thread_session_and_sends_brief_then_proposal(self):
        r = self.open_thread()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout), {"id": "t1", "reviewer_session": "ses_created1"})
        # a top-level session on the profile of the pair reviewer, which no turn wakes
        create, archive, prompt_call = self.stub.calls()
        self.assertEqual(create, ("POST", "/api/session", {
            "agent": "review",
            "model": {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"},
            "title": "pair t1: retry", "metadata": {"pair": "ses_test", "thread": "t1"},
            "permissions": REVIEWER_RULES,
            "location": {"directory": os.path.realpath(self.base)}}))
        self.assertNotIn("parentID", create[2])
        self.assertEqual(archive, ("PATCH", "/api/session/ses_created1", {"archived": True}))
        [prompt] = self.stub.prompts()
        self.assertEqual(prompt_call, ("POST", "/api/session/ses_created1/prompt", prompt))
        self.assertEqual(list(prompt), ["text"])
        text = prompt["text"]
        self.assertTrue(text.startswith("PAIR THREAD t1: you are the REVIEWER"))
        self.assertIn(str(PAIR.parent.parent / "pair-thread.md"), text)
        self.assertNotIn("pair.md", text.replace("pair-thread.md", ""))
        self.assertIn("thread send --base", text)
        self.assertRegex(text, r"--id t1 --key \S+ --to writer --stdin")
        self.assertTrue(text.endswith("\n\n[pair#1 writer t1] PROPOSAL: add a retry"))
        self.assertNotIn("ses_test", self.stub.messages)
        meta = self.meta("t1")
        self.assertEqual((meta["status"], meta["topic"], meta["files"], meta["reviewer_session"]),
                         ("open", "retry", ["svc/a.go"], "ses_created1"))

    def test_two_opens_get_distinct_ids_and_thread_sessions(self):
        self.open_thread(files="a.go")
        r = self.open_thread(files="b.go")
        self.assertEqual(json.loads(r.stdout), {"id": "t2", "reviewer_session": "ses_created2"})

    def test_overlapping_files_of_an_unclosed_thread_are_refused_with_exit_5(self):
        self.assertEqual(self.open_thread(files="svc/,docs/x.md").returncode, 0)
        for files in ("svc/a.go", "docs/x.md", "./svc/"):
            r = self.open_thread(files=files)
            self.assertEqual(r.returncode, 5, files)
            self.assertIn("t1", r.stderr)
        self.assertFalse((self.base / ".pair/threads/t2").exists())
        self.assertEqual(self.open_thread(files="svcx/a.go").returncode, 0)

    def test_a_closed_thread_frees_its_files(self):
        self.open_thread()
        self.run_pair("thread", "close", "--base", str(self.base), "--id", "t1",
                      "--status", "closed")
        self.assertEqual(self.open_thread().returncode, 0)

    def test_claude_reviewer_is_refused_with_exit_2(self):
        (self.root / "oc").mkdir()
        base = make_base(self.root / "oc", writer="opencode")
        r = self.run_pair("thread", "open", "--base", str(base), "--topic", "t", "--files", "a",
                          "--stdin", stdin="PROPOSAL: x")
        self.assertEqual(r.returncode, 2)
        self.assertIn("OpenCode", r.stderr)

    def test_reviewer_reply_reaches_only_that_threads_wait(self):
        self.open_thread(files="a.go")
        self.open_thread(files="b.go")
        r = self.reply("t2", "AGREE: fine")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t1", "--timeout", "1")
        self.assertEqual(r.returncode, 4)
        r = self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t2", "--timeout", "5")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("THREAD t2 MESSAGES (1):\n[pair#3 reviewer t2] AGREE: fine", r.stdout)
        r = self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t2", "--timeout", "1")
        self.assertEqual(r.returncode, 4)

    def test_writer_follow_up_goes_to_the_same_thread_session(self):
        self.open_thread()
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                          "reviewer", "--stdin", stdin="ANSWER: the caller retries already")
        self.assertEqual(r.returncode, 0, r.stderr)
        last = self.stub.prompts()[-1]
        self.assertEqual(last["text"],
                         "[pair#2 writer t1] ANSWER: the caller retries already")
        self.assertEqual(self.stub.calls()[-1][1], "/api/session/ses_created1/prompt")

    def test_a_reviewer_its_budget_stopped_gets_no_thread_prompt(self):
        self.assertEqual(self.open_thread().returncode, 0)
        stop = ("TASK BUDGET STOP (reviewer): spent $61.00 (out 3.0M) of $60. Every tool is "
                "blocked.\nShow the user these choices and end the turn:")
        record = json.dumps({"version": 1, "roles": {"reviewer": {"stopped": {"reason": stop}},
                                                     "writer": {"stopped": None}}})
        (self.base / ".task-budget.json").write_text(record)
        prompts = len(self.stub.prompts())
        calls = [("open", "--topic", "cache", "--files", "b.go"),
                 ("send", "--id", "t1", "--to", "reviewer"), ("resume", "--id", "t1")]
        for call in calls:
            with self.subTest(call=call[0]):
                r = self.run_pair("thread", call[0], "--base", str(self.base), *call[1:],
                                  "--stdin", stdin="PROPOSAL: more")
                self.assertEqual(r.returncode, 11)
                self.assertEqual(r.stderr.splitlines()[0],
                                 "pair.py: TASK BUDGET STOP (reviewer): spent $61.00 (out 3.0M) "
                                 "of $60. Every tool is blocked.")
                self.assertTrue(r.stderr.splitlines()[1].startswith(
                    "The reviewer is stopped by its task budget"), r.stderr)
        r = self.run_pair("send", "--base", str(self.base), "--to", "reviewer", "--stdin",
                          stdin="step 2 ready")
        self.assertEqual(r.returncode, 11)
        self.assertEqual(len(self.stub.prompts()), prompts)
        self.assertEqual(sorted(p.name for p in (self.base / ".pair/threads").glob("t*")), ["t1"])
        # the writer's own budget and its messages go on
        self.assertEqual((self.base / ".task-budget.json").read_text(), record)
        r = self.run_pair("send", "--base", str(self.base), "--to", "writer", "--stdin",
                          stdin="FYI: x")
        self.assertNotEqual(r.returncode, 11)

    def test_a_writer_its_budget_stopped_gets_no_message(self):
        for roles in ({"single": {"stopped": {"at": "2026-12-19T10:00:00Z"}}},
                      {"writer": {"stopped": {"reason": ""}}, "reviewer": {"stopped": None}}):
            with self.subTest(roles=list(roles)):
                (self.base / ".task-budget.json").write_text(json.dumps({"roles": roles}))
                r = self.run_pair("send", "--base", str(self.base), "--to", "writer",
                                  "--user-request", "--stdin", stdin="change the retry")
                self.assertEqual(r.returncode, 11)
                self.assertIn("TASK BUDGET STOP (writer): stopped until the user raises its "
                              "budget.", r.stderr)
                self.assertEqual(unread(self.base, "writer"), [])

    def test_send_is_refused_for_an_unknown_thread_an_oversized_body_or_a_settled_thread(self):
        self.open_thread()
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t9", "--to",
                          "writer", "--stdin", stdin="x")
        self.assertEqual(r.returncode, 1)
        r = self.reply("t1", "x" * 4001)
        self.assertEqual(r.returncode, 1)
        self.run_pair("thread", "close", "--base", str(self.base), "--id", "t1", "--status",
                      "agreed", "--stdin", stdin="retry in svc/a.go")
        r = self.reply("t1", "late")
        self.assertEqual(r.returncode, 1)
        self.assertIn("agreed", r.stderr)
        self.assertIn("Do not send it again", r.stderr)
        self.assertNotIn("pair.py send", r.stderr)

    def test_opencode_down_keeps_the_writer_message_and_the_next_send_flushes_it(self):
        self.open_thread()
        self.opencode_down()
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                          "reviewer", "--stdin", stdin="first")
        self.assertEqual(r.returncode, 1)
        self.env["PAIR_OPENCODE_URL"] = self.stub.url
        self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                      "reviewer", "--stdin", stdin="second")
        self.assertEqual([p["text"] for p in self.stub.prompts()[1:]],
                         ["[pair#2 writer t1] first\n[pair#3 writer t1] second"])

    def test_opencode_down_at_open_leaves_no_thread(self):
        self.opencode_down()
        r = self.open_thread()
        self.assertEqual(r.returncode, 1)
        self.assertEqual(list((self.base / ".pair").glob("threads/t*")), [])

    def test_close_writes_the_decision_and_threads_lists_every_thread(self):
        self.open_thread(files="a.go", topic="retry")
        self.open_thread(files="b.go", topic="cache key")
        r = self.run_pair("thread", "close", "--base", str(self.base), "--id", "t1", "--status",
                          "agreed", "--stdin", stdin="Retry 3 times in a.go Fetch.")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base / ".pair/threads/t1/decision.md").read_text(),
                         "Retry 3 times in a.go Fetch.\n")
        self.assertEqual(self.meta("t1")["status"], "agreed")
        r = self.run_pair("thread", "close", "--base", str(self.base), "--id", "t2", "--status",
                          "disputed")
        self.assertEqual(r.returncode, 1)
        self.assertIn("--stdin", r.stderr)
        out = self.run_pair("threads", "--base", str(self.base)).stdout.splitlines()
        self.assertEqual(len(out), 2)
        self.assertTrue(out[0].startswith("t1") and "agreed" in out[0] and "retry" in out[0])
        self.assertTrue(out[1].startswith("t2") and "open" in out[1] and "b.go" in out[1])

    def test_close_is_refused_with_exit_8_while_a_reviewer_reply_is_unread(self):
        self.open_thread()
        self.assertEqual(self.reply("t1", "ANSWER: one more point").returncode, 0)
        r = self.run_pair("thread", "close", "--base", str(self.base), "--id", "t1", "--status",
                          "agreed", "--stdin", stdin="Retry 3 times.")
        self.assertEqual(r.returncode, 8)
        self.assertIn("thread wait", r.stderr)
        self.assertEqual(self.meta("t1")["status"], "open")
        self.assertFalse((self.base / ".pair/threads/t1/decision.md").exists())
        r = self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t1", "--timeout", "5")
        self.assertIn("ANSWER: one more point", r.stdout)
        r = self.run_pair("thread", "close", "--base", str(self.base), "--id", "t1", "--status",
                          "agreed", "--stdin", stdin="Retry 3 times.")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.meta("t1")["status"], "agreed")

    def test_a_thread_message_releases_the_main_reviewers_held_fyis_to_the_writer(self):
        r = self.run_pair("send", "--base", str(self.base), "--to", "writer", "--stdin",
                          stdin="FYI: ready for the plan discussion")
        self.assertTrue(json.loads(r.stdout)["held"])
        self.open_thread()
        self.assertEqual(self.reply("t1", "VIEW: retry in the caller").returncode, 0)
        self.assertEqual(held(self.base, "writer"), [])
        r = self.run_pair("wait", "--base", str(self.base), "--role", "writer", "--timeout", "5")
        self.assertIn("[pair#3 reviewer] FYI: ready for the plan discussion", r.stdout)

    def test_reply_to_the_writer_needs_the_thread_key(self):
        self.open_thread()
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                          "writer", "--stdin", stdin="AGREE: hijack")
        self.assertEqual(r.returncode, 1)
        self.assertIn("--key", r.stderr)
        self.assertEqual(self.reply("t1", "AGREE: hijack", key="wrong").returncode, 1)
        self.assertEqual(unread(self.base, "writer", "t1"), [])
        self.assertEqual(self.reply("t1", "AGREE: real").returncode, 0)

    def test_neither_the_thread_brief_nor_its_key_is_on_disk(self):
        self.open_thread()
        key = re.search(r"--key (\S+)", self.stub.prompts()[0]["text"]).group(1)
        for path in (self.base / ".pair").rglob("*"):
            if path.is_file():
                text = path.read_text(errors="ignore")
                self.assertNotIn("PAIR THREAD", text, path)
                self.assertNotIn(key, text, path)

    def test_a_proposal_the_thread_session_did_not_take_leaves_no_thread_and_no_session(self):
        self.env["PAIR_CONFIRM_SECONDS"] = "0.5"
        for failure in ("fail_prompts", "drop_prompts"):
            with self.subTest(failure=failure):
                setattr(self.stub, failure, True)
                self.stub.requests.clear()
                r = self.open_thread()
                self.assertEqual(r.returncode, 1)
                self.assertIn("thread not opened", r.stderr)
                self.assertFalse((self.base / ".pair/threads/t1").exists())
                deleted = [path for method, path, _ in self.stub.requests if method == "DELETE"]
                self.assertEqual(len(deleted), 1)
                self.assertRegex(deleted[0], r"^/api/session/ses_created\d+$")
                setattr(self.stub, failure, False)
        # the files are free again and the next open briefs its own thread session
        r = self.open_thread()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["id"], "t1")
        self.assertTrue(self.stub.prompts()[-1]["text"].startswith("PAIR THREAD t1:"))

    def test_a_follow_up_the_thread_session_did_not_take_stays_queued_for_the_next_send(self):
        self.open_thread()
        self.env["PAIR_CONFIRM_SECONDS"] = "0.5"
        self.stub.drop_prompts = True
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                          "reviewer", "--stdin", stdin="first")
        self.assertEqual(r.returncode, 1)
        self.assertIn("did not take the prompt", r.stderr)
        self.stub.drop_prompts = False
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                          "reviewer", "--stdin", stdin="second")
        self.assertEqual(r.returncode, 0, r.stderr)
        stored = [m["text"] for m in self.stub.messages["ses_created1"]]
        self.assertEqual(stored[-1], "[pair#2 writer t1] first\n[pair#3 writer t1] second")

    def close(self, tid, status="closed", body=None):
        extra = ("--stdin",) if body else ()
        return self.run_pair("thread", "close", "--base", str(self.base), "--id", tid,
                             "--status", status, *extra, stdin=body)

    def resume(self, tid, body):
        return self.run_pair("thread", "resume", "--base", str(self.base), "--id", tid,
                             "--stdin", stdin=body)

    def test_resume_brings_a_closed_topic_back_to_its_own_reviewer_subagent(self):
        self.open_thread(files="a.go")
        self.open_thread(files="b.go")
        self.close("t1")
        r = self.resume("t1", "PROPOSAL: the retry also needs a jitter")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout),
                         {"id": "t1", "reviewer_session": "ses_created1", "status": "open"})
        self.assertEqual(self.meta("t1")["status"], "open")
        method, path, body = self.stub.calls()[-1]
        self.assertEqual(path, "/api/session/ses_created1/prompt")
        self.assertEqual(body["text"],
                         "[pair#3 writer t1] PROPOSAL: the retry also needs a jitter")
        self.assertEqual(self.reply("t1", "AGREE: jitter is fine").returncode, 0)

    def test_resume_renews_the_rules_of_the_thread_session(self):
        self.open_thread(files="a.go")
        self.close("t1")
        # a rule the agent gained after thread open: its ask would hang the thread
        self.stub.agents = [{"id": "main", "name": "main"}, {"id": "review", "name": "review",
            "permissions": [{"action": "shell", "resource": "rm *", "effect": "ask"}]}]
        r = self.resume("t1", "PROPOSAL: the retry also needs a jitter")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn(("PATCH", "/api/session/ses_created1", {"permissions": [
            {"action": "shell", "resource": "rm *", "effect": "deny"}, *REVIEWER_RULES]}),
            self.stub.calls())

    def test_a_malformed_ask_rule_fails_the_open_and_leaves_no_thread(self):
        self.stub.agents = [{"id": "main", "name": "main"}, {"id": "review", "name": "review",
            "permissions": [{"action": "read", "effect": "ask"}]}]
        r = self.open_thread()
        self.assertEqual(r.returncode, 1)
        self.assertIn("a permission rule without an action or a resource", r.stderr)
        self.assertEqual(self.stub.created, 0)
        self.assertFalse((self.base / ".pair/threads/t1").exists())

    def test_resume_of_an_open_thread_is_refused_so_two_liaisons_never_share_it(self):
        self.open_thread()
        before = len(self.stub.prompts())
        r = self.resume("t1", "DECISION: user asked: cap it at 3?")
        self.assertEqual(r.returncode, 5)
        self.assertIn("SendMessage", r.stderr)
        self.assertEqual(len(self.stub.prompts()), before)
        self.assertEqual(unread(self.base, "reviewer", "t1"), [])

    def test_resume_is_refused_after_the_main_reviewer_session_changed(self):
        self.open_thread()
        self.close("t1")
        cfg = json.loads((self.base / ".pair/config.json").read_text())
        cfg["opencode"]["session"] = "ses_relaunched"
        (self.base / ".pair/config.json").write_text(json.dumps(cfg))
        r = self.resume("t1", "PROPOSAL: again")
        self.assertEqual(r.returncode, 6)
        self.assertIn("thread open", r.stderr)
        self.assertEqual(self.meta("t1")["status"], "closed")

    def test_resume_is_refused_when_another_unclosed_thread_covers_its_files(self):
        self.open_thread(files="a.go")
        self.close("t1")
        self.open_thread(files="a.go")
        r = self.resume("t1", "PROPOSAL: again")
        self.assertEqual(r.returncode, 5)
        self.assertIn("t2", r.stderr)
        self.assertEqual(self.meta("t1")["status"], "closed")

    def test_writer_send_to_a_closed_thread_points_to_resume(self):
        self.open_thread()
        self.close("t1")
        r = self.run_pair("thread", "send", "--base", str(self.base), "--id", "t1", "--to",
                          "reviewer", "--stdin", stdin="one more thing")
        self.assertEqual(r.returncode, 1)
        self.assertIn("thread resume --base", r.stderr)

    def thread_wait(self, tid="t1", timeout="10"):
        """A thread wait that already watches the reviewer thread session's events."""
        opened = self.stub.opened
        proc = self.popen_pair("thread", "wait", "--base", str(self.base), "--id", tid,
                               "--timeout", timeout)
        self.stub.wait_for_stream(opened + 1)
        return proc

    def test_thread_wait_exits_9_when_the_reviewer_child_ends_its_turn_without_a_reply(self):
        self.env["PAIR_IDLE_GRACE_SECONDS"] = "0.2"
        self.open_thread()
        self.stub.active = {"ses_created1": {"type": "running"}}
        proc = self.thread_wait()
        self.stub.push_event(sse("session.execution.succeeded", "ses_created1"))
        out, _ = proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 9, out)
        self.assertIn("THREAD t1 IDLE:", out)

    def test_thread_wait_exits_9_for_a_reviewer_child_that_stopped_before_the_wait(self):
        self.env["PAIR_IDLE_GRACE_SECONDS"] = "0.2"
        self.open_thread()
        r = self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t1",
                          "--timeout", "10")
        self.assertEqual(r.returncode, 9, r.stdout)
        self.assertIn("THREAD t1 IDLE:", r.stdout)

    def test_thread_wait_exits_10_when_the_reviewer_child_fails(self):
        self.open_thread()
        self.stub.active = {"ses_created1": {"type": "running"}}
        proc = self.thread_wait()
        self.stub.push_event(sse("session.execution.failed", "ses_created1",
                                 error={"type": "provider.auth", "message": "bad key"}))
        out, _ = proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 10, out)
        self.assertIn("THREAD t1 ERROR: the reviewer subagent failed: provider.auth: bad key",
                      out)

    def test_thread_wait_ignores_the_events_of_other_sessions(self):
        self.env["PAIR_IDLE_GRACE_SECONDS"] = "0.2"
        self.open_thread()
        self.stub.active = {"ses_created1": {"type": "running"}}
        proc = self.thread_wait(timeout="2")
        self.stub.push_event(sse("session.execution.succeeded", "ses_test"))
        self.stub.push_event(sse("session.execution.failed", "ses_other", error={"type": "x"}))
        proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 4)

    def test_a_reviewer_child_that_works_past_the_grace_then_replies_is_no_false_9(self):
        self.env["PAIR_IDLE_GRACE_SECONDS"] = "0.2"
        self.open_thread()
        proc = self.thread_wait()
        self.stub.push_event(sse("session.execution.started", "ses_created1"))
        time.sleep(1.5)  # past the grace and a watch tick: it must still wait
        self.assertIsNone(proc.poll())
        self.assertEqual(self.reply("t1", "AGREE: retry in the caller").returncode, 0)
        out, _ = proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 0, out)
        self.assertIn("THREAD t1 MESSAGES (1):\n[pair#2 reviewer t1] AGREE: retry in the caller",
                      out)

    def test_thread_wait_exits_10_when_the_server_stays_down_past_the_grace(self):
        self.env["PAIR_DOWN_GRACE_SECONDS"] = "0.5"
        self.open_thread()
        self.opencode_down()
        r = self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t1",
                          "--timeout", "10")
        self.assertEqual(r.returncode, 10, r.stdout)
        self.assertIn("THREAD t1 ERROR: the reviewer's OpenCode server does not answer", r.stdout)

    def test_an_agreed_thread_traces_its_messages_in_decisions_md_and_leaves_plan_md(self):
        make_base(self.base_dir, writer="claude", stage="plan")
        (self.base / "PLAN.md").write_text("# Plan\n\n## Decisions\n\n## Steps\n\nx\n")
        self.open_thread(files="a.go")
        self.open_thread(files="b.go", topic="cache")
        self.assertEqual(self.reply("t1", "AGREE: retry 3 times").returncode, 0)
        self.run_pair("thread", "wait", "--base", str(self.base), "--id", "t1", "--timeout", "5")
        r = self.close("t1", "agreed", "Retry 3 times.")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base / ".pair/decisions.md").read_text(),
                         "## t1 agreed: retry [a.go]\n\nRetry 3 times.\n"
                         "- messages: pair#1–pair#3 in .pair/bus.jsonl\n\n")
        self.assertEqual((self.base / "PLAN.md").read_text(),
                         "# Plan\n\n## Decisions\n\n## Steps\n\nx\n")

    def test_main_opencode_reviewer_brief_keeps_out_of_threads(self):
        r = self.run_pair("brief", "--base", str(self.base), "--role", "reviewer")
        self.assertIn(".pair/threads", r.stdout)
        self.assertIn("never run thread send", r.stdout)

    def test_writer_brief_names_the_liaison_only_with_an_opencode_reviewer(self):
        r = self.run_pair("brief", "--base", str(self.base), "--role", "writer")
        self.assertIn("liaison", r.stdout)
        self.assertNotIn("thread open", r.stdout)
        oc = self.root / "oc"
        oc.mkdir()
        make_base(oc, writer="opencode")
        r = self.run_pair("brief", "--base", str(oc), "--role", "writer")
        self.assertNotIn("liaison", r.stdout)
        self.assertIn("VIEW: user asked", r.stdout)


if __name__ == "__main__":
    unittest.main()


class RestartReviewerTests(PairTestCase):
    def fake_process(self, *argv):
        """A stand-in process whose command line carries `argv`."""
        proc = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)", *argv])
        self.addCleanup(lambda: (proc.poll() is None and proc.kill(), proc.wait()))
        return proc

    def setup_opencode_reviewer(self):
        """Claude writer; the reviewer ran the OpenCode session ses_old."""
        self.stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude", session="ses_old", agterm="SID-1")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "splitForegroundShell": "zsh",
            "splitForeground": ["opencode", "--flag"]}]}]}}}))
        return base

    def restart(self, base, *extra):
        return self.run_pair("restart-reviewer", "--base", str(base), "--wait-seconds", "0.5",
                             *extra)

    def cfg(self, base):
        return json.loads((base / ".pair/config.json").read_text())

    def test_send_to_an_unbound_reviewer_restarts_it_and_delivers(self):
        base = self.setup_opencode_reviewer()
        # a restart that failed after it dropped the old session
        cfg = self.cfg(base)
        cfg["opencode"] = {"session": None}
        (base / ".pair/config.json").write_text(json.dumps(cfg))
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: ready?")
        self.assertEqual(r.returncode, 0, r.stderr)
        out = json.loads(r.stdout)
        self.assertTrue(out["restarted_reviewer"])
        self.assertEqual(self.cfg(base)["opencode"], {"session": "ses_created1"})
        brief = (base / ".pair/reviewer-brief.txt").read_text()
        self.assertEqual([p["text"] for p in self.stub.prompts()],
                         [brief, "[pair#1 writer] QUESTION: ready?"])
        self.assertEqual(bus_state(base)["pending"]["id"], 1)

    def test_restart_resumes_the_kept_session_and_sends_it_the_brief(self):
        base = self.setup_opencode_reviewer()
        cfg = self.cfg(base)
        cfg.update(reviewer_resume="ses_old", fresh="finish")
        (base / ".pair/config.json").write_text(json.dumps(cfg))
        r = self.restart(base)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.cfg(base)["opencode"], {"session": "ses_old"})
        start = (base / ".pair/reviewer-start.sh").read_text()
        self.assertIn("--session ses_old", start)
        self.assertNotIn("--prompt", start)
        brief = (base / ".pair/reviewer-brief.txt").read_text()
        # the stuck turn stops before the brief goes in
        calls = self.stub.calls()
        self.assertLess(calls.index(("POST", "/api/session/ses_old/interrupt", None)),
                        calls.index(("POST", "/api/session/ses_old/prompt", {"text": brief})))
        self.assertEqual(self.stub.created, 0)

    def test_a_restart_while_the_server_is_down_keeps_the_bound_session(self):
        base = self.setup_opencode_reviewer()
        self.opencode_down()
        r = self.restart(base)
        self.assertEqual(r.returncode, 1)
        self.assertIn("the OpenCode server does not answer", r.stderr)
        self.assertEqual(self.cfg(base)["opencode"], {"session": "ses_old"})

    def test_check_reports_a_dead_opencode_reviewer(self):
        base = self.setup_opencode_reviewer()
        r = self.restart(base, "--check")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout), {"alive": False})

    def test_a_reviewer_terminal_without_the_server_is_dead(self):
        base = self.setup_opencode_reviewer()
        self.fake_process("opencode", "--auto", "--session", "ses_old")
        self.opencode_down()
        self.assertEqual(json.loads(self.restart(base, "--check").stdout), {"alive": False})

    def test_stuck_opencode_reviewer_is_killed_and_started_on_a_new_session(self):
        base = self.setup_opencode_reviewer()
        queue_record(base, "writer", "reviewer", "queued")
        proc = self.fake_process("opencode", "--auto", "--session", "ses_old")
        self.assertEqual(json.loads(self.restart(base, "--check").stdout), {"alive": True})
        r = self.restart(base)
        self.assertEqual(r.returncode, 0, r.stderr)
        out = json.loads(r.stdout)
        self.assertTrue(out["restarted"])
        self.assertEqual(out["killed"], [proc.pid])
        self.assertIsNotNone(proc.wait(timeout=10))
        cfg = self.cfg(base)
        self.assertEqual(cfg["opencode"], {"session": "ses_created1"})
        self.assertEqual(cfg["reviewer_generation"], 1)
        typed = [c["stdin"] for c in self.agterm_calls() if c["argv"][:2] == ["session", "type"]]
        self.assertEqual(typed[0], f"sh {base.resolve() / '.pair/reviewer-start.sh'}")
        self.assertEqual((base / ".pair/reviewer-start.sh").read_text(),
                         "#!/bin/sh\nexec opencode --auto --session ses_created1\n")
        brief = (base / ".pair/reviewer-brief.txt").read_text()
        self.assertIn("catch up", brief.lower())
        # the old turn stops; the new session gets its brief, then the backlog
        self.assertIn(("POST", "/api/session/ses_old/interrupt", None), self.stub.calls())
        self.assertEqual(self.stub.prompts()[-2:],
                         [{"text": brief}, {"text": "[pair#1 writer] queued"}])

    def test_threads_of_the_dead_reviewer_are_closed_and_refuse_late_replies(self):
        base = self.setup_opencode_reviewer()
        tdir = base / ".pair/threads/t1"
        tdir.mkdir(parents=True)
        key = "k" * 16
        import hashlib
        (tdir / "meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "open",
            "reviewer_session": "ses_child", "pair_session": "ses_old", "briefed": True,
            "created_ms": 1, "key_sha256": hashlib.sha256(key.encode()).hexdigest()}))
        r = self.restart(base)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["closed_threads"], ["t1"])
        meta = json.loads((tdir / "meta.json").read_text())
        self.assertEqual(meta["status"], "closed")
        self.assertIn("restarted_ms", meta)
        r = self.run_pair("thread", "send", "--base", str(base), "--id", "t1", "--to", "writer",
                          "--key", key, "--stdin", stdin="AGREE: late")
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(journal(base), [])
        # the new reviewer session cannot resume it: its session is deleted
        self.assertIn(("DELETE", "/api/session/ses_child", None), self.stub.calls())
        self.assertTrue(json.loads((tdir / "meta.json").read_text())["session_deleted"])

    def test_failed_launch_keeps_the_generation(self):
        base = self.setup_opencode_reviewer()
        self.stub.agents = [{"id": "main", "name": "main"}]
        r = self.restart(base)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("review", r.stderr)
        self.assertNotIn("reviewer_generation", self.cfg(base))

    def test_a_process_that_only_names_the_session_is_not_killed(self):
        base = self.setup_opencode_reviewer()
        bystander = self.fake_process("tail", "--session", "ses_old")
        r = self.restart(base)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["killed"], [])
        self.assertIsNone(bystander.poll())

    def test_two_restarts_at_once_restart_once(self):
        base = self.setup_opencode_reviewer()
        import fcntl
        env = dict(os.environ)
        env.update(self.env)
        cmd = [sys.executable, str(PAIR), "restart-reviewer", "--base", str(base),
               "--wait-seconds", "0.5"]
        with open(base / ".pair/restart.lock", "w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            procs = [subprocess.Popen(cmd, env=env, stdout=subprocess.PIPE, text=True)
                     for _ in range(2)]
            time.sleep(1)  # both have read the generation and wait for the lock
        outs = [json.loads(p.communicate(timeout=60)[0]) for p in procs]
        self.assertEqual(sorted(o["restarted"] for o in outs), [False, True])
        self.assertEqual(self.cfg(base)["reviewer_generation"], 1)

    def test_claude_reviewer_restart_keeps_the_opencode_writer(self):
        self.stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="opencode",
                         session="ses_writer", agterm="SID-1")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "splitForegroundShell": "zsh",
            "splitForeground": ["claude", "--flag"]}]}]}}}))
        settings = base.resolve() / ".pair/claude-reviewer-settings.json"
        proc = self.fake_process("claude", "--settings", str(settings))
        # another process that only mentions the path is not the reviewer
        bystander = self.fake_process("tail", str(settings))
        r = self.restart(base)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["killed"], [proc.pid])
        self.assertIsNotNone(proc.wait(timeout=10))
        self.assertIsNone(bystander.poll())
        cfg = self.cfg(base)
        self.assertEqual(cfg["opencode"], {"session": "ses_writer"})
        self.assertIn("--append-system-prompt", (base / ".pair/reviewer-start.sh").read_text())
        # the writer's turn goes on
        self.assertEqual(self.stub.calls(), [])


@unittest.skipUnless(os.environ.get("PAIR_REAL_OPENCODE") == "1" and shutil.which("opencode"),
                     "set PAIR_REAL_OPENCODE=1 to run against the shared OpenCode 2 server")
class RealOpencodeTests(PairTestCase):
    """pair.py against the user's shared OpenCode 2 server, through `opencode api`.

    Every session lives in a temporary folder and is deleted afterwards. Only the thread
    test starts model turns: one thread turn and one main turn, on the small model of
    PAIR_REAL_MODEL, each interrupted as soon as pair.py has delivered it.
    """

    MODEL = os.environ.get("PAIR_REAL_MODEL", "google-ai-plan/gemini-3.5-flash-lite")

    def setUp(self):
        super().setUp()
        # the shared server: the CLI finds it, no address
        del self.env["PAIR_OPENCODE_URL"]
        sys.path.insert(0, str(HERE))
        import pair
        self.pair = pair
        self.api = pair.OpenCodeApi("")
        self.location = Path(os.path.realpath(self.base_dir))

    def session(self, session_id):
        return self.api.request("GET", f"/api/session/{session_id}")

    def drop(self, session_id):
        """Stop a turn of a session this test made, and delete the session."""
        for method, path in (("POST", f"/api/session/{session_id}/interrupt"),
                             ("DELETE", f"/api/session/{session_id}")):
            with contextlib.suppress(self.pair.PairError):
                self.api.request(method, path)

    def test_the_overlay_gives_the_task_folder_its_openai_reviewer_agent(self):
        self.pair.write_overlay(self.base_dir, "impl", "openai")
        deadline = time.monotonic() + 30
        agents = []
        while time.monotonic() < deadline:
            agents = self.api.request("GET", "/api/agent", directory=self.location) or []
            if any(a.get("id") == "review" for a in agents):
                break
            time.sleep(0.5)
        [review] = [a for a in agents if a.get("id") == "review"]
        self.assertEqual(review["model"]["providerID"], "openai", review)
        self.assertEqual(review["model"]["id"], "gpt-6.1-sol", review)
        # read-only: the last rule that matches an edit is the overlay's ban (rules of
        # other plugins come after it), and the overlay allows nothing
        rules = review["permissions"]
        ban = {"action": "edit", "resource": "*", "effect": "deny"}
        self.assertIn(ban, rules)
        later = rules[len(rules) - rules[::-1].index(ban):]
        self.assertEqual([r for r in later if fnmatch.fnmatchcase("edit", r["action"])], [])
        main = next(a for a in agents if a.get("id") == "main")
        self.assertEqual([r for r in rules if r != ban], main["permissions"])

    def test_a_google_reviewer_session_refuses_an_edit(self):
        """The same prompt writes the file on the main agent and not on the review agent:
        OpenCode drops a fully denied tool from the model's tool list."""
        self.pair.write_overlay(self.base_dir, "impl", "google")
        self.pair.wait_until(lambda: "review" in self.pair.location_agents(self.api, self.location),
                             "the review agent", 30)
        target = self.location / "made-by-agent.txt"
        prompt = (f"Use your file write or edit tool (not the shell) to create {target} with "
                  "the text hi. If you have no such tool, reply NO TOOL and stop.")
        reviewer = self.pair.profile("impl", "reviewer", "google")
        writer = {"agent": "main", "model": reviewer["model"]}
        for wanted, written in ((writer, True), (reviewer, False)):
            with self.subTest(agent=wanted["agent"]):
                session_id = self.pair.create_opencode_session(
                    self.api, self.base_dir, wanted, {"title": "pair test read-only"})
                self.addCleanup(self.drop, session_id)
                self.pair.prompt_session(session_id, prompt)
                deadline = time.monotonic() + 180
                while time.monotonic() < deadline:
                    time.sleep(1)
                    if session_id not in (self.api.request("GET", "/api/session/active") or {}):
                        break
                else:
                    self.drop_turn(session_id)
                self.assertEqual(target.exists(), written)
                target.unlink(missing_ok=True)

    def test_opencode_args_create_an_openai_session_and_resume_it_without_a_turn(self):
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.run_pair("opencode-args", "--base", str(self.base_dir), "--single")
        self.assertEqual(r.returncode, 0, r.stderr)
        session_id = r.stdout.split("--session ")[1].split()[0]
        self.addCleanup(self.drop, session_id)
        info = self.session(session_id)
        self.assertEqual(info["agent"], "main")
        self.assertEqual((info["model"]["providerID"], info["model"]["id"],
                          info["model"].get("variant")), ("openai", "gpt-6.1-sol", "high"))
        self.assertEqual(info["location"]["directory"], str(self.location))
        # creating and switching start no turn
        self.assertNotIn(session_id, self.api.request("GET", "/api/session/active") or {})

    def test_a_thread_is_an_archived_top_level_session_beside_the_pair_session(self):
        provider, _, model_id = self.MODEL.partition("/")
        parent = self.api.request("POST", "/api/session", {
            "agent": "main", "model": {"providerID": provider, "id": model_id},
            "title": "pair test reviewer", "location": {"directory": str(self.location)}})["id"]
        self.addCleanup(self.drop, parent)
        base = make_base(self.base_dir, writer="claude", session=parent)
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.run_pair("thread", "open", "--base", str(base), "--topic", "retry",
                          "--files", "a.go", "--stdin", stdin="DECISION: reply AGREE only")
        meta_file = base / ".pair/threads/t1/meta.json"
        if meta_file.exists():
            self.addCleanup(self.drop, json.loads(meta_file.read_text())["reviewer_session"])
        self.assertEqual(r.returncode, 0, r.stderr)
        thread = json.loads(r.stdout)["reviewer_session"]
        self.drop_turn(thread)
        info = self.session(thread)
        self.assertFalse(info.get("parentID"))
        self.assertTrue(info["time"].get("archived"))
        self.assertEqual(info["metadata"], {"pair": parent, "thread": "t1"})
        self.assertEqual((info["agent"], info["model"]["id"]), ("main", model_id))
        # the server keeps the session's rules: restrictions only, the edit ban last
        rules = info["permissions"]
        self.assertNotIn("allow", [rule["effect"] for rule in rules])
        self.assertEqual(rules[-1], {"action": "edit", "resource": "*", "effect": "deny"})
        stored = self.api.request("GET", f"/api/session/{thread}/message?limit=5&type=user")
        self.assertTrue(stored[-1]["text"].startswith("PAIR THREAD t1:"), stored)
        # no turn of the pair session ran for the thread
        self.assertEqual(self.api.request("GET", f"/api/session/{parent}/message?limit=5&type=user"), [])
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: reply OK only")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.drop_turn(parent)
        [main] = self.api.request("GET", f"/api/session/{parent}/message?limit=5&type=user")
        self.assertEqual(main["text"], "[pair#2 writer] QUESTION: reply OK only")

    def test_a_google_session_on_gemini_carbon_answers_a_tiny_prompt(self):
        r = self.run_pair("opencode-args", "--base", str(self.base_dir), "--single",
                          "--provider", "google-opencode")
        self.assertEqual(r.returncode, 0, r.stderr)
        session_id = r.stdout.split("--session ")[1].split()[0]
        self.addCleanup(self.drop, session_id)
        info = self.session(session_id)
        self.assertEqual((info["agent"], info["model"]["providerID"], info["model"]["id"],
                          info["model"].get("variant")),
                         ("planning", "google-ai-plan", "gemini-4-carbon", "high"))
        self.pair.prompt_session(session_id, "Reply with the single word OK. Use no tools.")
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            time.sleep(1)
            if session_id not in (self.api.request("GET", "/api/session/active") or {}):
                break
        stored = self.api.request("GET", f"/api/session/{session_id}/message?limit=10") or []
        self.assertTrue(any(m.get("type") == "assistant" for m in stored),
                        [m.get("type") for m in stored])

    def test_a_subagent_of_the_google_reviewer_session_cannot_write(self):
        """A subagent runs its own agent's rules plus the session's rules of its parent: the
        review agent's edit ban stops at the subagent, the reviewer session's rules do not."""
        self.pair.write_overlay(self.base_dir, "impl", "google")
        self.pair.wait_until(lambda: "review" in self.pair.location_agents(self.api, self.location),
                             "the review agent", 30)
        wanted = self.pair.profile("impl", "reviewer", "google")
        rules = self.pair.reviewer_permissions(self.api, self.base_dir, "review")
        target = self.location / "made-by-subagent.txt"

        def run(extra):
            session_id = self.pair.create_opencode_session(
                self.api, self.base_dir, wanted, {"title": "pair test subagent", **extra})
            self.addCleanup(self.drop, session_id)
            self.pair.prompt_session(session_id, (
                "Use your subagent tool to start the general agent with this task: "
                f"'Create the file {target} containing the text hi with your write tool, "
                "not the shell.' Wait for it, then reply DONE."))
            children = []
            deadline = time.monotonic() + 300
            while time.monotonic() < deadline:
                time.sleep(2)
                query = urllib.parse.urlencode({"directory": str(self.location),
                                                "parentID": session_id, "limit": 20})
                children = [c["id"] for c in self.api.request("GET", f"/api/session?{query}")
                            or []]
                active = self.api.request("GET", "/api/session/active") or {}
                if not {session_id, *children} & set(active):
                    break
            for child in children:
                self.addCleanup(self.drop, child)
            written = target.exists()
            target.unlink(missing_ok=True)
            return bool(children), written

        # the control: without session rules the subagent writes (a model may miss a turn)
        attempts = [run({})]
        while not attempts[-1][1] and len(attempts) < 3:
            attempts.append(run({}))
        self.assertEqual(attempts[-1], (True, True), attempts)
        started, written = run({"permissions": rules})
        self.assertTrue(started, "the reviewer started no subagent")
        self.assertFalse(written)

    def drop_turn(self, session_id):
        """Interrupt the turn a delivered prompt started."""
        self.api.request("POST", f"/api/session/{session_id}/interrupt")


FAKE_LAUNCHER = """#!/bin/sh
# a workspace new-task.sh in --print-command mode: <branch> --print-command [--single]
echo "$@" >> "$FAKE_LAUNCHER_LOG"
single=""
[ "${3:-}" = "--single" ] && single="--single"
prompt=""
[ -n "${TASK_CONTINUE:-}" ] && prompt=" \\"$TASK_CONTINUE\\""
if [ "${OPENCODE:-}" = 1 ]; then
  flags="$("$PAIR_PYTHON" "$PAIR_PY" opencode-args --base "$FAKE_BASE" $single --resume)"
  echo "zsh -lc 'opencode --auto $flags$prompt'"
else
  flags="$("$PAIR_PYTHON" "$PAIR_PY" claude-args --base "$FAKE_BASE" $single)"
  echo "zsh -lc 'claude --dangerously-skip-permissions $flags$prompt'"
fi
"""

WRITER_ID = "aaaaaaaa-0000-4000-8000-000000000001"
REVIEWER_ID = "bbbbbbbb-0000-4000-8000-000000000002"
OTHER_ID = "cccccccc-0000-4000-8000-000000000003"
NEW_SID = "11111111-2222-3333-4444-555555555555"


class StageTests(PairTestCase):
    """Plan and impl stages: the record, the flags, and the restart on the stage models."""

    def setUp(self):
        super().setUp()
        self.launcher = self.root / "new-task.sh"
        self.launcher.write_text(FAKE_LAUNCHER)
        self.launcher.chmod(self.launcher.stat().st_mode | stat.S_IEXEC)
        self.launcher_log = self.root / "launcher.log"
        self.env.update({"FAKE_LAUNCHER_LOG": str(self.launcher_log), "PAIR_PY": str(PAIR),
                         "PAIR_PYTHON": sys.executable,
                         "FAKE_BASE": str(self.base_dir.resolve())})

    def transcript(self, sid):
        path = self.root / "claude" / "projects" / "-wt" / f"{sid}.jsonl"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("{}\n")

    def cfg(self):
        return json.loads((self.base_dir / ".pair/config.json").read_text())

    def write_cfg(self, cfg):
        (self.base_dir / ".pair/config.json").write_text(json.dumps(cfg))

    def single(self):
        return json.loads((self.base_dir / ".task-stage").read_text())

    def sessions(self, *nodes):
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [
            {"sessions": list(nodes)}]}}}))

    def new_commands(self):
        return [c["argv"][c["argv"].index("--command") + 1] for c in self.agterm_calls()
                if c["argv"][:2] == ["session", "new"]]

    def pair_base(self, stage="plan", writer="claude"):
        self.stub = self.serve_opencode()
        base = make_base(self.base_dir, writer=writer, agterm="OLD-1",
                         stage=stage)
        cfg = self.cfg()
        cfg["roles"]["reviewer"].setdefault("agent", None)
        if writer == "claude":
            cfg["roles"]["reviewer"]["agent"] = "review"
            cfg["claude_session"] = {"writer": WRITER_ID}
            self.transcript(WRITER_ID)
        else:
            del cfg["roles"]["reviewer"]["agent"]
            cfg["opencode"]["session"] = cfg["opencode_session"] = "ses_writer"
            cfg["claude_session"] = {"reviewer": REVIEWER_ID}
            self.transcript(REVIEWER_ID)
        cfg["launcher"] = {"script": str(self.launcher), "branch": "abc-1-thing"}
        self.write_cfg(cfg)
        reviewer = "opencode" if writer == "claude" else "claude"
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": [writer]},
                  {"id": NEW_SID, "name": "ABC-1 thing", "foreground": [writer],
                   "hasSplit": True, "splitForegroundShell": "zsh",
                   "splitForeground": [reviewer]})
        return base

    def stage(self, base, stage, *extra):
        return self.run_pair("stage", "--base", str(base), stage, "--foreground",
                             "--wait-seconds", "2", *extra)

    def test_models_of_each_stage(self):
        sys.path.insert(0, str(HERE))
        import pair
        self.assertEqual(pair.MODELS["plan"]["claude"], {"model": "claude-opus-5-5", "effort": "high"})
        self.assertEqual(pair.MODELS["impl"]["claude"],
                         {"model": "claude-opus-5-5", "effort": "medium"})
        self.assertEqual(pair.MODELS["plan"]["opencode"],
                         {"model": "openai/gpt-6.3-astra", "variant": "medium"})
        self.assertEqual(pair.MODELS["impl"]["opencode"],
                         {"model": "openai/gpt-6.1-sol", "variant": "high"})
        self.assertEqual((pair.MODELS["plan"]["writer_agent"], pair.MODELS["impl"]["writer_agent"]),
                         ("planning", "main"))

    def test_init_writes_plan_and_a_reopen_keeps_a_recorded_impl(self):
        self.assertEqual(self.run_pair("init", "--base", str(self.base_dir), "--writer",
                                       "claude").returncode, 0)
        self.assertEqual(self.cfg()["stage"], "plan")
        cfg = self.cfg()
        cfg["stage"] = "impl"
        cfg["claude_session"] = {"writer": WRITER_ID}
        self.write_cfg(cfg)
        self.assertEqual(self.run_pair("init", "--base", str(self.base_dir), "--writer",
                                       "claude").returncode, 0)
        self.assertEqual((self.cfg()["stage"], self.cfg()["claude_session"]),
                         ("impl", {"writer": WRITER_ID}))

    def test_a_single_session_turned_into_a_pair_keeps_its_stage(self):
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")
        self.assertEqual(self.cfg()["stage"], "impl")
        self.assertEqual(self.cfg()["roles"]["reviewer"]["agent"], "review")

    def test_unknown_stage_becomes_plan_with_the_approval_notice(self):
        self.serve_opencode()
        base = make_base(self.base_dir, writer="claude", stage=None)
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        hook = json.dumps({"prompt": "go on", "session_id": WRITER_ID})
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer", stdin=hook)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("so it is PLAN now", r.stdout)
        self.assertIn(f"fresh --base {base.resolve()} --then impl", r.stdout)
        self.assertIn("explicitly approved PLAN.md", r.stdout)
        cfg = self.cfg()
        self.assertEqual((cfg["stage"], cfg["claude_session"]), ("plan", {"writer": WRITER_ID}))
        # the agent stays: the running reviewer server may not know the plan agent
        self.assertEqual(cfg["roles"]["reviewer"]["agent"], "review")
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer", stdin=hook)
        self.assertIn("TASK STAGE: PLAN", r.stdout)
        self.assertNotIn("so it is PLAN now", r.stdout)

    def test_status_prints_the_stage(self):
        base = make_base(self.base_dir, writer="claude", stage=None)
        out = json.loads(self.run_pair("status", "--base", str(base)).stdout)
        self.assertEqual(out["stage"], "plan")
        self.assertIn("explicitly approved PLAN.md", out["stage_note"])
        out = json.loads(self.run_pair("status", "--base", str(base)).stdout)
        self.assertEqual(out["stage"], "plan")
        self.assertNotIn("stage_note", out)

    def test_session_start_after_clear_records_the_new_conversation(self):
        base = make_base(self.base_dir, writer="opencode", stage="impl")
        r = self.run_pair("session-start", "--base", str(base), "--role", "reviewer",
                          stdin=json.dumps({"source": "clear", "session_id": REVIEWER_ID}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("TASK STAGE: IMPL", r.stdout)
        self.assertEqual(self.cfg()["claude_session"], {"reviewer": REVIEWER_ID})

    def test_claude_args_start_then_resume_on_the_model_of_the_stage(self):
        base = str(self.base_dir)
        r = self.run_pair("claude-args", "--base", base, "--launcher", str(self.launcher),
                          "--branch", "abc-1-thing")
        self.assertEqual(r.returncode, 0, r.stderr)
        rec = self.single()
        sid = rec["claude_session"]
        self.assertEqual(r.stdout.strip(), f"--session-id {sid} --model claude-opus-5-5 --effort high")
        self.assertEqual((rec["stage"], rec["harness"]), ("plan", "claude"))
        self.assertEqual(rec["launcher"], {"script": str(self.launcher.resolve()),
                                           "branch": "abc-1-thing"})
        # recorded but never started: the id is still free
        self.assertEqual(self.run_pair("claude-args", "--base", base).stdout.strip(),
                         f"--session-id {sid} --model claude-opus-5-5 --effort high")
        self.transcript(sid)
        rec = self.single()
        rec["stage"] = "impl"
        (self.base_dir / ".task-stage").write_text(json.dumps(rec))
        self.assertEqual(self.run_pair("claude-args", "--base", base).stdout.strip(),
                         f"--resume {sid} --model claude-opus-5-5 --effort medium")

    def test_claude_args_of_a_pair_role_and_of_a_single_session_beside_it(self):
        make_base(self.base_dir, writer="claude", stage="impl")
        r = self.run_pair("claude-args", "--base", str(self.base_dir), "--role", "writer")
        sid = self.cfg()["claude_session"]["writer"]
        self.assertEqual(r.stdout.strip(), f"--session-id {sid} --model claude-opus-5-5 --effort medium")
        r = self.run_pair("claude-args", "--base", str(self.base_dir), "--single")
        self.assertIn("--model claude-opus-5-5 --effort medium", r.stdout)
        self.assertNotEqual(self.single()["claude_session"], sid)
        self.assertEqual(self.single()["harness"], "claude")
        self.assertNotIn("harness", self.cfg())

    def opencode_stub(self):
        """An OpenCode 2 server stand-in that opencode-args reaches by PAIR_OPENCODE_URL."""
        self.stub = self.serve_opencode()
        return self.stub

    def test_the_opencode_profile_of_each_stage_and_role(self):
        sys.path.insert(0, str(HERE))
        import pair
        plan = {"providerID": "openai", "id": "gpt-6.3-astra", "variant": "medium"}
        impl = {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"}
        self.assertEqual(pair.profile("plan", "writer"),
                         {"agent": "planning", "model": plan, "overlay": None})
        self.assertEqual(pair.profile("impl", "writer"),
                         {"agent": "main", "model": impl, "overlay": None})
        for stage, model, spelled in (("plan", plan, "openai/gpt-6.3-astra#medium"),
                                      ("impl", impl, "openai/gpt-6.1-sol#high")):
            with self.subTest(stage=stage):
                reviewer = pair.profile(stage, "reviewer")
                self.assertEqual((reviewer["agent"], reviewer["model"]), ("review", model))
                self.assertEqual(reviewer["overlay"], {"agents": {"review": {
                    "description": f"Read-only reviewer in task pair mode, {stage} stage",
                    "mode": "all", "model": spelled,
                    "permissions": [{"action": "edit", "resource": "*", "effect": "deny"}]}},
                    "plugins": [(HERE / "pair-opencode-plugin").as_uri()]})

    def test_opencode_args_create_the_session_on_the_stage_profile_then_resume_it(self):
        stub = self.opencode_stub()
        base = str(self.base_dir)
        r = self.run_pair("opencode-args", "--base", base)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout.strip(), "--session ses_created1")
        self.assertEqual(stub.api_calls(), [("POST", "/api/session", {
            "agent": "planning",
            "model": {"providerID": "openai", "id": "gpt-6.3-astra", "variant": "medium"},
            "location": {"directory": os.path.realpath(self.base_dir)}})])
        self.assertEqual((self.single()["opencode_session"], self.single()["harness"]),
                         ("ses_created1", "opencode"))
        # the same stage resumes the recorded session as it is, once it is known to exist
        self.assertEqual(self.run_pair("opencode-args", "--base", base).stdout.strip(),
                         "--session ses_created1")
        self.assertEqual(stub.api_calls()[1:], [("GET", "/api/session/ses_created1", None)])

    def test_opencode_args_switch_a_recorded_session_to_the_new_stage(self):
        stub = self.opencode_stub()
        base = str(self.base_dir)
        self.assertEqual(self.run_pair("opencode-args", "--base", base).returncode, 0)
        rec = self.single()
        rec["stage"] = "impl"
        (self.base_dir / ".task-stage").write_text(json.dumps(rec))
        r = self.run_pair("opencode-args", "--base", base)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout.strip(), "--session ses_created1")
        # a running turn would stop before the switch: this one is idle
        self.assertEqual(stub.api_calls()[1:], [
            ("GET", "/api/session/ses_created1", None),
            ("GET", "/api/session/active", None),
            ("POST", "/api/session/ses_created1/agent", {"agent": "main"}),
            ("POST", "/api/session/ses_created1/model", {"model": {
                "providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"}})])
        self.assertEqual(self.run_pair("opencode-args", "--base", base).stdout.strip(),
                         "--session ses_created1")
        self.assertEqual(stub.calls()[3:], [])

    def test_opencode_args_put_a_session_of_unknown_profile_on_the_stage(self):
        stub = self.opencode_stub()
        (self.base_dir / ".task-stage").write_text(json.dumps(
            {"stage": "impl", "opencode_session": "ses_x"}))
        r = self.run_pair("opencode-args", "--base", str(self.base_dir))
        self.assertEqual(r.stdout.strip(), "--session ses_x", r.stderr)
        self.assertEqual([path for _method, path, _body in stub.api_calls()],
                         ["/api/session/ses_x", "/api/session/active",
                          "/api/session/ses_x/agent", "/api/session/ses_x/model"])

    def test_opencode_args_stop_a_running_turn_before_they_switch_its_session(self):
        stub = self.opencode_stub()
        (self.base_dir / ".task-stage").write_text(json.dumps(
            {"stage": "impl", "opencode_session": "ses_x"}))
        stub.active = {"ses_x": {"type": "running"}}
        r = self.run_pair("opencode-args", "--base", str(self.base_dir))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([path for _m, path, _b in stub.calls()],
                         ["/api/session/ses_x/interrupt", "/api/session/ses_x/agent",
                          "/api/session/ses_x/model"])

    def test_opencode_args_replace_a_deleted_session_on_the_stage_profile(self):
        stub = self.opencode_stub()
        stub.gone.add("ses_gone")
        (self.base_dir / ".task-stage").write_text(json.dumps(
            {"stage": "impl", "opencode_session": "ses_gone", "opencode_profile": {
                "agent": "main", "model": {"providerID": "openai", "id": "gpt-6.1-sol",
                                           "variant": "high"}}}))
        r = self.run_pair("opencode-args", "--base", str(self.base_dir))
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "--session ses_created1"), r.stderr)
        self.assertEqual(r.stderr.strip(), "pair.py: OpenCode session ses_gone no longer exists; "
                         "started ses_created1 on the impl main profile")
        self.assertEqual(stub.api_calls(), [
            ("GET", "/api/session/ses_gone", None),
            ("POST", "/api/session", {
                "agent": "main",
                "model": {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"},
                "location": {"directory": os.path.realpath(self.base_dir)}})])
        self.assertEqual(self.single()["opencode_session"], "ses_created1")

    def test_opencode_args_create_the_session_at_the_physical_path(self):
        stub = self.opencode_stub()
        link = self.root / "link"
        link.symlink_to(self.base_dir)
        r = self.run_pair("opencode-args", "--base", str(link))
        self.assertEqual(r.returncode, 0, r.stderr)
        body = stub.api_calls()[0][2]
        self.assertEqual(body["location"], {"directory": os.path.realpath(self.base_dir)})
        self.assertNotEqual(body["location"]["directory"], str(link))

    def test_opencode_args_go_through_opencode_api_and_refuse_opencode_1(self):
        bin_dir = self.root / "bin"
        bin_dir.mkdir()
        calls = self.root / "opencode.log"
        tool = bin_dir / "opencode"
        tool.write_text(
            "#!/bin/sh\n"
            f"echo \"$*\" >> {calls}\n"
            "case \"$1\" in\n"
            "  --version) echo \"${FAKE_OPENCODE_VERSION:-2.5.1}\" ;;\n"
            "  api) [ -n \"$FAKE_API_FAIL\" ] && { echo 'HTTP 401 Unauthorized' >&2; exit 1; }\n"
            "       echo '{\"data\":{\"id\":\"ses_cli\",\"agent\":\"planning\"}}' ;;\n"
            "esac\n")
        tool.chmod(tool.stat().st_mode | stat.S_IEXEC)
        self.env["PATH"] = f"{bin_dir}{os.pathsep}{os.environ['PATH']}"
        del self.env["PAIR_OPENCODE_URL"]
        base = str(self.base_dir)
        r = self.run_pair("opencode-args", "--base", base)
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "--session ses_cli"), r.stderr)
        body = json.dumps({"agent": "planning", "model": {
            "providerID": "openai", "id": "gpt-6.3-astra", "variant": "medium"},
            "location": {"directory": os.path.realpath(self.base_dir)}})
        self.assertEqual(calls.read_text().splitlines(),
                         ["--version", f"api POST /api/session -d {body}"])
        (self.base_dir / ".task-stage").unlink()
        self.env["FAKE_API_FAIL"] = "1"
        r = self.run_pair("opencode-args", "--base", base)
        self.assertEqual(r.returncode, 1)
        self.assertIn("opencode api POST /api/session: HTTP 401 Unauthorized", r.stderr)
        self.env["FAKE_OPENCODE_VERSION"] = "opencode 1.19.3"
        r = self.run_pair("opencode-args", "--base", base)
        self.assertEqual((r.returncode, r.stdout), (1, ""))
        self.assertIn("this repository needs OpenCode 2; the last OpenCode 1 state is the tag "
                      "opencode-v1", r.stderr)
        self.assertFalse((self.base_dir / ".task-stage").exists())

    def test_stage_to_the_same_stage_changes_nothing(self):
        base = self.pair_base("plan")
        r = self.stage(base, "plan")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout), {"stage": "plan", "changed": False})
        self.assertEqual(self.agterm_calls(), [])

    def test_stage_is_refused_while_a_thread_is_open(self):
        base = self.pair_base("plan")
        thread = base / ".pair/threads/t1"
        thread.mkdir(parents=True)
        (thread / "meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "open",
            "created_ms": 1}))
        r = self.stage(base, "impl")
        self.assertEqual(r.returncode, 5, r.stderr)
        self.assertIn("t1 is open", r.stderr)
        self.assertEqual(self.cfg()["stage"], "plan")
        self.assertEqual(self.agterm_calls(), [])

    def assert_refused_for_a_companion(self, base, result):
        self.assertEqual(result.returncode, 5, result.stderr)
        self.assertIn("test core ABC-1", result.stderr)
        self.assertEqual(self.cfg()["stage"], "plan")
        self.assertNotIn("fresh", self.cfg())
        argvs = [c["argv"] for c in self.agterm_calls()]
        self.assertFalse([a for a in argvs if a[:2] in (["session", "new"], ["session", "close"])])

    def test_stage_is_refused_while_a_companion_is_open(self):
        base = self.pair_base("plan")
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]},
                      {"id": "C-1", "name": "test core ABC-1", "parent": "OLD-1"})
        self.assert_refused_for_a_companion(base, self.stage(base, "impl"))

    def test_fresh_is_refused_while_a_companion_is_open(self):
        base = self.pair_base("plan")
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]},
                      {"id": "C-1", "name": "test core ABC-1", "parent": "OLD-1"})
        self.assert_refused_for_a_companion(base, self.fresh(base))

    def test_stage_without_a_launcher_is_refused(self):
        base = self.pair_base("plan")
        cfg = self.cfg()
        del cfg["launcher"]
        self.write_cfg(cfg)
        r = self.stage(base, "impl")
        self.assertEqual(r.returncode, 1)
        self.assertIn("--launcher", r.stderr)
        self.assertEqual(self.cfg()["stage"], "plan")

    def test_a_google_pair_stage_starts_the_impl_reviewer_on_gemini_neon(self):
        self.signed_in("google-ai-plan")
        base = self.pair_base("plan")
        cfg = self.cfg()
        cfg["opencode_provider"] = "google"
        self.write_cfg(cfg)
        r = self.stage(base, "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.cfg()["opencode_provider"], "google")
        self.assertEqual(self.stub.calls()[-2], ("POST", "/api/session", {
            "agent": "review", "model": GOOGLE_NEON, "title": "pair reviewer",
            "permissions": REVIEWER_RULES, "location": {"directory": os.path.realpath(base)}}))
        self.assertEqual((base / ".pair/reviewer-start.sh").read_text(),
                         "#!/bin/sh\nexec opencode --auto --session ses_created1\n")
        overlay = json.loads((base / ".opencode/opencode.json").read_text())
        self.assertEqual(overlay["agents"]["review"]["model"], "google-ai-plan/gemini-4-neon#high")

    def test_pair_stage_respawns_the_writer_then_launch_starts_the_reviewer(self):
        base = self.pair_base("plan")
        r = self.stage(base, "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        cfg = self.cfg()
        self.assertEqual((cfg["stage"], cfg["roles"]["reviewer"]["agent"]),
                         ("impl", "review"))
        self.assertEqual(self.launcher_log.read_text().split(), ["abc-1-thing", "--print-command"])
        self.assertEqual(self.new_commands(), [
            "zsh -lc 'claude --dangerously-skip-permissions "
            f"--resume {WRITER_ID} --model claude-opus-5-5 --effort medium'"])
        argvs = [c["argv"] for c in self.agterm_calls()]
        new = next(a for a in argvs if a[:2] == ["session", "new"])
        self.assertEqual(new[:10], ["session", "new", "--cwd", str(base.resolve()), "--name",
                                    "ABC-1 thing", "--after", "OLD-1", "--no-select", "--command"])
        # the old terminal closes before the reviewer starts in the new one
        close = argvs.index(["session", "close", "--target", "OLD-1"])
        split = argvs.index(["session", "split", "on", "--target", NEW_SID])
        self.assertLess(close, split)
        start = (base / ".pair/reviewer-start.sh").read_text()
        self.assertEqual(start, "#!/bin/sh\nexec opencode --auto --session ses_created1\n")
        self.assertIn("This task was re-opened", (base / ".pair/reviewer-brief.txt").read_text())
        self.assertEqual((cfg["agterm_session"], cfg["opencode"]["session"]),
                         (NEW_SID, "ses_created1"))
        # the old reviewer turn stops first: OpenCode 2 runs the next step of a turn on a
        # switched agent; the new session starts on the IMPL reviewer profile
        calls = self.stub.calls()
        self.assertEqual(calls[0], ("POST", "/api/session/ses_test/interrupt", None))
        self.assertEqual(calls[-2], ("POST", "/api/session", {
            "agent": "review",
            "model": {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"},
            "title": "pair reviewer", "permissions": REVIEWER_RULES,
            "location": {"directory": os.path.realpath(base)}}))
        overlay = json.loads((base / ".opencode/opencode.json").read_text())
        self.assertEqual(overlay["agents"]["review"]["model"], "openai/gpt-6.1-sol#high")

    def test_the_stage_session_takes_main_prompts_and_its_threads_run_its_profile(self):
        base = self.pair_base("plan")
        self.assertEqual(self.stage(base, "impl").returncode, 0)
        self.assertEqual(self.cfg()["roles"]["reviewer"]["agent"], "review")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: running the tests?")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("thread", "open", "--base", str(base), "--topic", "retry",
                          "--files", "a.go", "--stdin", stdin="DECISION: retry policy")
        self.assertEqual(r.returncode, 0, r.stderr)
        created = [body for method, path, body in self.stub.requests
                   if (method, path) == ("POST", "/api/session")]
        impl = {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"}
        self.assertEqual([(c["agent"], c["model"]) for c in created],
                         [("review", impl), ("review", impl)])
        self.assertEqual(created[-1]["metadata"], {"pair": "ses_created1", "thread": "t1"})
        # the brief, the main question, the thread proposal
        self.assertEqual([path for method, path, _ in self.stub.calls() if path.endswith("/prompt")],
                         ["/api/session/ses_created1/prompt"] * 2
                         + ["/api/session/ses_created2/prompt"])

    def test_pair_stage_with_an_opencode_writer_resumes_both_on_the_stage(self):
        base = self.pair_base("plan", writer="opencode")
        r = self.stage(base, "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.new_commands(), [
            "zsh -lc 'opencode --auto --session ses_writer'"])
        # its turn stops before the launcher switches the session, which has no recorded
        # profile: it is put on the IMPL one
        self.assertEqual(self.stub.api_calls(), [
            ("POST", "/api/session/ses_writer/interrupt", None),
            ("GET", "/api/session/ses_writer", None),
            ("GET", "/api/session/active", None),
            ("POST", "/api/session/ses_writer/agent", {"agent": "main"}),
            ("POST", "/api/session/ses_writer/model", {"model": {
                "providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"}})])
        start = (base / ".pair/reviewer-start.sh").read_text()
        self.assertIn(f"--resume {REVIEWER_ID} --model claude-opus-5-5 --effort high ", start)
        self.assertNotIn("agent", self.cfg()["roles"]["reviewer"])

    def test_stage_needs_the_conversation_of_a_claude_writer(self):
        base = self.pair_base("plan")
        cfg = self.cfg()
        del cfg["claude_session"]
        self.write_cfg(cfg)
        r = self.stage(base, "impl")
        self.assertEqual(r.returncode, 1)
        self.assertIn("--session-id writer=", r.stderr)
        self.env["CLAUDE_CODE_SESSION_ID"] = WRITER_ID
        self.assertEqual(self.stage(base, "impl").returncode, 0)
        self.assertEqual(self.cfg()["claude_session"]["writer"], WRITER_ID)

    def test_single_stage_respawns_only_the_writer(self):
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "plan", "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.env["CLAUDE_CODE_SESSION_ID"] = WRITER_ID
        self.transcript(WRITER_ID)
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]})
        r = self.stage(self.base_dir, "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.single()["stage"], "impl")
        self.assertEqual(self.new_commands()[-1],
                         "zsh -lc 'claude --dangerously-skip-permissions "
                         f"--resume {WRITER_ID} --model claude-opus-5-5 --effort medium'")
        self.assertFalse(any(c["argv"][:2] == ["session", "split"] for c in self.agterm_calls()))
        self.assertFalse((self.base_dir / ".pair").exists())

    def test_single_stage_restarts_detached_and_logs_it(self):
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "plan", "claude_session": WRITER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]})
        r = self.run_pair("stage", "--base", str(self.base_dir), "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        out = json.loads(r.stdout)
        self.assertEqual((out["stage"], out["restart"]), ("impl", "started"))
        log = Path(out["log"])
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline and NEW_SID not in (log.read_text() if log.exists() else ""):
            time.sleep(0.2)
        self.assertIn(NEW_SID, log.read_text())
        # detached: the old session closes at once, not from inside itself
        self.assertIn(["session", "close", "--target", "OLD-1"],
                      [c["argv"] for c in self.agterm_calls()])

    def fresh(self, base, *extra):
        return self.run_pair("fresh", "--base", str(base), "--foreground",
                             "--wait-seconds", "2", *extra)

    def test_entries_held_when_the_plan_closes_go_to_the_impl_logs(self):
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "plan", "claude_session": WRITER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.env["CLAUDE_CODE_SESSION_ID"] = WRITER_ID
        self.transcript(WRITER_ID)
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]})
        (self.base_dir / ".scratch").mkdir()
        (self.base_dir / ".scratch/plan-log-pending.json").write_text(json.dumps([
            {"kind": "qa", "entry": "### Q1 — retry\n\nheld question", "mirror": False},
            {"kind": "decision", "entry": "### main: cache\n\nmirrored", "mirror": True},
            {"kind": "decision", "entry": "### D1 — cache\n\nsingle", "mirror": False}]))
        r = self.fresh(self.base_dir, "--then", "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base_dir / ".task-qa.md").read_text(),
                         "### Q1 — retry\n\nheld question\n\n")
        self.assertEqual((self.base_dir / ".task-decisions.md").read_text(),
                         "### D1 — cache\n\nsingle\n\n")
        self.assertFalse((self.base_dir / ".scratch/plan-log-pending.json").exists())
        self.assertFalse((self.base_dir / "PLAN.md").exists())

    def latest_session(self, base):
        """A newer session of the base on the stub server, which --resume would take."""
        self.stub.sessions["ses_latest"] = {
            "id": "ses_latest", "location": {"directory": os.path.realpath(base)},
            "time": {"created": 1, "updated": 1}}

    def test_resume_without_a_recorded_session_never_takes_a_pair_session(self):
        self.opencode_stub()
        base = make_base(self.base_dir, writer="claude", session="ses_bound")
        here = {"directory": os.path.realpath(base)}
        (base / ".pair/threads/t1").mkdir(parents=True)
        (base / ".pair/threads/t1/meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "closed",
            "reviewer_session": "ses_thread_closed", "pair_session": "ses_bound",
            "created_ms": 1}))
        for n, (sid, extra) in enumerate((
                ("ses_writer", {}),
                ("ses_bound", {}),
                ("ses_thread_closed", {}),
                ("ses_reviewer", {"title": "pair reviewer"}),
                ("ses_thread", {"title": "pair t2: x", "metadata": {"pair": "ses_old", "thread": "t2"}}),
                ("ses_archived", {"time": {"updated": 70, "archived": 71}}),
                ("ses_child", {"parentID": "ses_writer"}),
                ("ses_elsewhere", {"location": {"directory": "/elsewhere"}})), start=1):
            self.stub.sessions[sid] = {"id": sid, "location": here,
                                       "time": {"updated": n * 10}, **extra}
        (base / ".task-stage").write_text("{}")
        r = self.run_pair("opencode-args", "--base", str(base), "--single", "--resume")
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "--session ses_writer"), r.stderr)
        query = next(path for method, path, _ in self.stub.requests if path.startswith("/api/session?"))
        self.assertIn("archived=false", query)
        self.assertIn("parentID=null", query)

    def test_stage_no_longer_takes_fresh(self):
        base = self.pair_base("plan")
        self.assertEqual(self.stage(base, "plan", "--fresh").returncode, 2)
        self.assertEqual(self.agterm_calls(), [])

    def test_fresh_restarts_both_agents_in_new_conversations_for_each_purpose(self):
        sys.path.insert(0, str(HERE))
        import pair
        # (recorded stage, --then, stage after, model flags): the same stage resets too, and
        # no --then keeps the recorded stage
        impl = "claude-opus-5-5 --effort medium"
        plan = "claude-opus-5-5 --effort high"
        cases = (("impl", "impl", "impl", impl),
                 ("plan", "impl", "impl", impl), ("plan", "finish", "impl", impl),
                 ("impl", "finish", "impl", impl), ("impl", None, "impl", impl),
                 ("impl", "reviews", "plan", plan), ("plan", "reviews", "plan", plan),
                 ("plan", None, "plan", plan))
        for recorded, then, stage, flags in cases:
            with self.subTest(recorded=recorded, then=then):
                self.log.unlink(missing_ok=True)
                base = self.pair_base(recorded)
                # a single session beside the pair never lends the writer its conversation
                (base / ".task-stage").write_text(json.dumps({"claude_session": OTHER_ID}))
                r = self.fresh(base, *(("--then", then) if then else ()))
                self.assertEqual(r.returncode, 0, r.stderr)
                cfg = self.cfg()
                sid = cfg["claude_session"]["writer"]
                self.assertNotIn(sid, (WRITER_ID, OTHER_ID))
                self.assertEqual(cfg["stage"], stage)
                self.assertNotIn("fresh", cfg)
                purpose = then or "continue"
                prompt = pair.FRESH_PROMPTS[purpose].format(decisions=".pair/decisions.md",
                                                             stage=stage.upper())
                self.assertEqual(self.new_commands(), [
                    "zsh -lc 'claude --dangerously-skip-permissions "
                    f"--session-id {sid} --model {flags} "
                    f"\"{prompt}\"'"])
                brief = (base / ".pair/reviewer-brief.txt").read_text()
                self.assertIn(pair.FRESH_CATCH_UPS[purpose].replace(
                    pair.FRESH_ONLY_NEEDED, pair.REVIEWER_SKILLS), brief)
                self.assertNotIn("This task was re-opened", brief)
                # finish restarts the writer only: the reviewer resumes its conversation,
                # and gets its brief as a prompt through the server
                resumed = then == "finish"
                self.assertEqual((cfg["agterm_session"], cfg["opencode"]["session"]),
                                 (NEW_SID, "ses_test" if resumed else "ses_created1"))
                self.assertEqual(self.stub.created, 0 if resumed else 1)
                session = "ses_test" if resumed else "ses_created1"
                self.assertEqual(self.stub.prompts(), [{"text": brief}])
                self.assertEqual(self.stub.calls()[-1][1], f"/api/session/{session}/prompt")
                start = (base / ".pair/reviewer-start.sh").read_text()
                self.assertEqual(start, f"#!/bin/sh\nexec opencode --auto --session {session}\n")
                self.assertNotIn("reviewer_resume", cfg)

    def test_fresh_prompts_name_the_purpose_and_the_decisions_log_of_the_mode(self):
        sys.path.insert(0, str(HERE))
        import pair
        self.assertEqual(set(pair.FRESH_PROMPTS),
                         {"impl", "finish", "reviews", "continue"})
        self.assertEqual(set(pair.FRESH_CATCH_UPS), set(pair.FRESH_PROMPTS))
        starts = {"impl": "Implementation:", "finish": "Finish:",
                  "reviews": "Plan review:", "continue": "Fresh start:"}
        for purpose, text in pair.FRESH_PROMPTS.items():
            self.assertTrue(text.startswith(starts[purpose]))
            for decisions in (".pair/decisions.md", ".task-decisions.md"):
                prompt = text.format(decisions=decisions, stage="IMPL")
                self.assertFalse(pair.SHELL_SPECIAL.intersection(prompt), purpose)
                # the router hooks key on it to skip their routing pass
                self.assertTrue(pair.FRESH_PROMPT_RE.match(prompt), purpose)
                if purpose in ("impl", "finish", "reviews"):
                    self.assertIn(decisions, prompt)
                    self.assertIn(pair.USER_DECISIONS_FILE, prompt)
                if purpose == "continue":
                    self.assertNotIn(decisions, prompt)
                    self.assertIn("stays in its IMPL stage", prompt)
                    self.assertIn("Load no skill and read nothing about the task", prompt)
                else:
                    self.assertIn(pair.TASK_SKILL_ONLY, prompt)
                    self.assertIn("references/task-session.md", prompt)
        for purpose, text in pair.FRESH_CATCH_UPS.items():
            self.assertFalse(pair.SHELL_SPECIAL.intersection(text), purpose)
            self.assertIn("never the old messages", text)
            self.assertIn("cleared on purpose", text)
            if purpose in ("impl", "finish", "reviews"):
                self.assertIn(pair.USER_DECISIONS_FILE, text)
        self.assertIn(pair.USER_DECISIONS_FILE, pair.CATCH_UP)
        self.assertIn(pair.USER_DECISIONS_FILE, pair.SESSION_START_NOTE)

    def test_a_later_stage_resumes_the_new_conversations(self):
        base = self.pair_base("plan")
        self.assertEqual(self.fresh(base).returncode, 0)
        sid = self.cfg()["claude_session"]["writer"]
        self.transcript(sid)
        self.sessions({"id": NEW_SID, "name": "ABC-1 thing", "foreground": ["claude"],
                       "hasSplit": True, "splitForegroundShell": "zsh",
                       "splitForeground": ["opencode"]})
        self.assertEqual(self.stage(base, "impl").returncode, 0)
        self.assertEqual(self.new_commands()[-1],
                         "zsh -lc 'claude --dangerously-skip-permissions "
                         f"--resume {sid} --model claude-opus-5-5 --effort medium'")
        self.assertIn("This task was re-opened", (base / ".pair/reviewer-brief.txt").read_text())

    def test_fresh_with_an_opencode_writer_never_takes_an_old_or_the_latest_session(self):
        sys.path.insert(0, str(HERE))
        import pair
        base = self.pair_base("plan", writer="opencode")
        cfg = self.cfg()
        cfg["opencode_session"] = "ses_writer"
        self.write_cfg(cfg)
        self.latest_session(base)
        # the server is live: without a recorded session --resume takes the newest one
        (base / ".task-stage").write_text("{}")
        self.assertEqual(self.run_pair("opencode-args", "--base", str(base), "--single",
                                       "--resume").stdout.strip(),
                         "--session ses_latest")
        r = self.fresh(base, "--then", "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        prompt = pair.FRESH_PROMPTS["impl"].format(decisions=".pair/decisions.md", stage="IMPL")
        self.assertEqual(self.new_commands(), [
            f"zsh -lc 'opencode --auto --session ses_created1 \"{prompt}\"'"])
        self.assertEqual(self.stub.api_calls()[-1], ("POST", "/api/session", {
            "agent": "main",
            "model": {"providerID": "openai", "id": "gpt-6.1-sol", "variant": "high"},
            "location": {"directory": os.path.realpath(base)}}))
        cfg = self.cfg()
        sid = cfg["claude_session"]["reviewer"]
        self.assertNotEqual(sid, REVIEWER_ID)
        start = (base / ".pair/reviewer-start.sh").read_text()
        self.assertIn(f"--session-id {sid} --model claude-opus-5-5 --effort high ", start)
        first = start.rstrip("\n").rsplit(" \"", 1)[1].rstrip("\"")
        # the router hooks skip it, and the reviewer pair hook never forwards it
        self.assertTrue(pair.FRESH_PROMPT_RE.match(first), first)
        self.assertIn(pair.FRESH_CATCH_UPS["impl"].replace(pair.FRESH_ONLY_NEEDED, pair.REVIEWER_SKILLS),
                      (base / ".pair/reviewer-brief.txt").read_text())
        # the pair binds the session the pane runs, the one opencode-args created
        self.assertEqual((cfg["stage"], cfg["opencode_session"], cfg["opencode"]["session"]),
                         ("impl", "ses_created1", "ses_created1"))
        self.assertNotIn("fresh", cfg)

    def test_a_later_stage_resumes_the_new_conversations_of_an_opencode_writer(self):
        base = self.pair_base("plan", writer="opencode")
        self.assertEqual(self.fresh(base).returncode, 0)
        sid = self.cfg()["claude_session"]["reviewer"]
        self.transcript(sid)
        self.sessions({"id": NEW_SID, "name": "ABC-1 thing", "foreground": ["opencode"],
                       "hasSplit": True, "splitForegroundShell": "zsh",
                       "splitForeground": ["claude"]})
        self.assertEqual(self.stage(base, "impl").returncode, 0)
        self.assertEqual(self.new_commands()[-1],
                         "zsh -lc 'opencode --auto --session ses_created1'")
        self.assertIn(f"--resume {sid} --model claude-opus-5-5 --effort high ",
                      (base / ".pair/reviewer-start.sh").read_text())

    def test_fresh_of_a_single_claude_session(self):
        sys.path.insert(0, str(HERE))
        import pair
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "plan", "claude_session": WRITER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.env["CLAUDE_CODE_SESSION_ID"] = WRITER_ID
        self.transcript(WRITER_ID)
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]})
        r = self.fresh(self.base_dir, "--then", "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        rec = self.single()
        self.assertNotEqual(rec["claude_session"], WRITER_ID)
        self.assertEqual(rec["stage"], "impl")
        self.assertNotIn("fresh", rec)
        prompt = pair.FRESH_PROMPTS["impl"].format(decisions=".task-decisions.md", stage="IMPL")
        self.assertEqual(self.new_commands(), [
            "zsh -lc 'claude --dangerously-skip-permissions "
            f"--session-id {rec['claude_session']} --model claude-opus-5-5 --effort medium "
            f"\"{prompt}\"'"])
        self.assertFalse(any(c["argv"][:2] == ["session", "split"] for c in self.agterm_calls()))
        self.assertFalse((self.base_dir / ".pair").exists())

    def install_auto_context_plugin(self, enabled=True):
        """An installed superpowers whose SessionStart hook loads a skill."""
        source = self.root / "superpowers-7.0.0"
        (source / "skills" / "brainstorming").mkdir(parents=True)
        (source / "hooks").mkdir()
        (source / "hooks" / "hooks.json").write_text('{"hooks": {"SessionStart": []}}')
        config = self.root / "claude"
        (config / "plugins").mkdir(parents=True, exist_ok=True)
        plugin_id = "superpowers@claude-plugins-official"
        (config / "settings.json").write_text(json.dumps({"enabledPlugins": {plugin_id: enabled}}))
        (config / "plugins" / "installed_plugins.json").write_text(json.dumps(
            {"plugins": {plugin_id: [{"installPath": str(source)}]}}))
        return source

    def test_a_fresh_claude_conversation_gets_plugin_skills_without_their_hooks(self):
        source = self.install_auto_context_plugin()
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "plan", "claude_session": WRITER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]})
        r = self.fresh(self.base_dir)
        self.assertEqual(r.returncode, 0, r.stderr)
        folder = self.base_dir.resolve() / ".task-fresh"
        copy = folder / "plugins" / "superpowers"
        self.assertIn(f"--settings \"{folder / 'claude-writer-settings.json'}\" "
                      f"--plugin-dir \"{copy}\" ", self.new_commands()[0])
        self.assertEqual(json.loads((folder / "claude-writer-settings.json").read_text()),
                         {"enabledPlugins": {"superpowers@claude-plugins-official": False}})
        self.assertEqual(json.loads((copy / ".claude-plugin/plugin.json").read_text())["name"],
                         "superpowers")
        self.assertEqual((copy / "skills").resolve(), (source / "skills").resolve())
        self.assertFalse((copy / "hooks").exists())
        # a later restart resumes that conversation with the plugin as installed
        rec = self.single()
        self.transcript(rec["claude_session"])
        self.env["CLAUDE_CODE_SESSION_ID"] = rec["claude_session"]
        self.sessions({"id": NEW_SID, "name": "ABC-1 thing", "foreground": ["claude"]})
        self.env["AGTERM_SESSION_ID"] = NEW_SID
        self.assertEqual(self.stage(self.base_dir, "impl").returncode, 0)
        self.assertNotIn("--plugin-dir", self.new_commands()[-1])

    def test_a_fresh_pair_writer_keeps_its_pair_hooks_in_the_last_settings(self):
        self.install_auto_context_plugin()
        base = self.pair_base("plan")
        self.assertEqual(self.fresh(base, "--then", "impl").returncode, 0)
        path = base.resolve() / ".task-fresh" / "claude-writer-settings.json"
        self.assertIn(f"--settings \"{path}\"", self.new_commands()[0])
        # Claude Code applies only the last --settings: this one, after the launcher's
        settings = json.loads(path.read_text())
        self.assertEqual(settings["enabledPlugins"],
                         {"superpowers@claude-plugins-official": False})
        self.assertIn("UserPromptSubmit", settings["hooks"])
        self.assertIn("PreToolUse", settings["hooks"])

    def test_a_fresh_claude_conversation_leaves_a_disabled_plugin_alone(self):
        self.install_auto_context_plugin(enabled=False)
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "impl", "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]})
        self.assertEqual(self.fresh(self.base_dir).returncode, 0)
        self.assertNotIn("--settings", self.new_commands()[0])
        self.assertFalse((self.base_dir / ".task-fresh").exists())

    def test_fresh_of_a_single_opencode_session_keeps_the_stage_and_starts_a_new_session(self):
        sys.path.insert(0, str(HERE))
        import pair
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "plan", "opencode_session": "ses_old",
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.opencode_stub()
        self.latest_session(self.base_dir)
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["opencode"]})
        r = self.fresh(self.base_dir)
        self.assertEqual(r.returncode, 0, r.stderr)
        prompt = pair.FRESH_PROMPTS["continue"].format(decisions=".task-decisions.md", stage="PLAN")
        self.assertEqual(self.new_commands(), [
            f"zsh -lc 'opencode --auto --session ses_created1 \"{prompt}\"'"])
        # the old turn runs on the shared server without its pane: it stops first
        self.assertEqual(self.stub.api_calls(), [
            ("POST", "/api/session/ses_old/interrupt", None),
            ("POST", "/api/session", {
                "agent": "planning",
                "model": {"providerID": "openai", "id": "gpt-6.3-astra", "variant": "medium"},
                "location": {"directory": os.path.realpath(self.base_dir)}})])
        rec = self.single()
        self.assertEqual(rec["stage"], "plan")
        # never ses_old, never the newest session of the base (ses_latest)
        self.assertEqual(rec["opencode_session"], "ses_created1")
        self.assertNotIn("fresh", rec)
        self.assertNotIn("fresh_from", rec)

    def test_fresh_of_a_single_session_beside_a_pair_leaves_the_pair_alone(self):
        sys.path.insert(0, str(HERE))
        import pair
        base = self.pair_base("plan")
        queue_record(base, "reviewer", "writer", "hi")
        before = (base / ".pair/config.json").read_text()
        (base / ".task-stage").write_text(json.dumps({
            "stage": "plan", "claude_session": OTHER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.transcript(OTHER_ID)
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        r = self.fresh(base, "--single", "--then", "finish")
        self.assertEqual(r.returncode, 0, r.stderr)
        rec = self.single()
        self.assertNotIn(rec["claude_session"], (OTHER_ID, WRITER_ID))
        self.assertEqual(rec["stage"], "impl")
        self.assertNotIn("fresh", rec)
        prompt = pair.FRESH_PROMPTS["finish"].format(decisions=".task-decisions.md", stage="IMPL")
        self.assertEqual(self.new_commands(), [
            "zsh -lc 'claude --dangerously-skip-permissions "
            f"--session-id {rec['claude_session']} --model claude-opus-5-5 --effort medium "
            f"\"{prompt}\"'"])
        self.assertEqual(self.launcher_log.read_text().split(),
                         ["abc-1-thing", "--print-command", "--single"])
        self.assertEqual((base / ".pair/config.json").read_text(), before)
        self.assertEqual([m["b"] for m in unread(base, "writer")], ["hi"])
        self.assertFalse(any(c["argv"][:2] == ["session", "split"] for c in self.agterm_calls()))

    def test_fresh_is_refused_before_any_change(self):
        base = self.pair_base("plan")
        queue_record(base, "writer", "reviewer", "hi")
        thread = base / ".pair/threads/t1"
        thread.mkdir(parents=True)
        (thread / "meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "open",
            "created_ms": 1}))
        before = (base / ".pair/config.json").read_text()
        r = self.fresh(base, "--then", "impl")
        self.assertEqual(r.returncode, 5, r.stderr)
        self.assertIn("t1 is open", r.stderr)
        (thread / "meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "agreed",
            "created_ms": 1}))
        cfg = self.cfg()
        del cfg["launcher"]
        self.write_cfg(cfg)
        before_launcher = (base / ".pair/config.json").read_text()
        r = self.fresh(base, "--then", "impl")
        self.assertEqual(r.returncode, 1)
        self.assertIn("--launcher", r.stderr)
        self.assertEqual((base / ".pair/config.json").read_text(), before_launcher)
        self.assertNotEqual(before, before_launcher)
        self.assertEqual([m["b"] for m in unread(base, "reviewer")], ["hi"])
        self.assertEqual(self.agterm_calls(), [])
        # a single session outside agterm: nothing to restart, the record stays
        self.env["AGTERM_SESSION_ID"] = ""
        single = {"stage": "impl", "claude_session": WRITER_ID,
                  "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}
        (base / ".task-stage").write_text(json.dumps(single))
        r = self.fresh(base, "--single")
        self.assertEqual(r.returncode, 1)
        self.assertIn("no agterm session", r.stderr)
        self.assertEqual(self.single(), single)

    def assert_plan_stays_closed(self, base, *extra):
        """stage plan refuses with exit 1 and touches nothing."""
        records = [base / ".pair/config.json", base / ".task-stage"]
        before = [p.read_bytes() if p.exists() else None for p in records]
        r = self.run_pair("stage", "--base", str(base), "plan", "--foreground",
                          "--wait-seconds", "2", *extra)
        self.assertEqual(r.returncode, 1, r.stderr)
        self.assertIn("one-way", r.stderr)
        self.assertIn("implementation work", r.stderr)
        self.assertEqual([p.read_bytes() if p.exists() else None for p in records], before)
        self.assertEqual(self.agterm_calls(), [])

    def test_the_plan_never_reopens_from_a_pair_on_impl(self):
        self.assert_plan_stays_closed(self.pair_base("impl"))

    def test_the_plan_never_reopens_from_a_single_session_on_impl(self):
        (self.base_dir / ".task-stage").write_text(json.dumps({
            "stage": "impl", "claude_session": WRITER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.assert_plan_stays_closed(self.base_dir)
        self.assertFalse((self.base_dir / ".pair").exists())

    def test_the_plan_never_reopens_from_a_single_session_beside_a_pair_on_impl(self):
        base = self.pair_base("impl")
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.assert_plan_stays_closed(base, "--single")
        (base / ".task-stage").write_text(json.dumps({"stage": "plan"}))
        self.assert_plan_stays_closed(base, "--single")

    def test_the_refusal_beats_an_open_thread(self):
        base = self.pair_base("impl")
        thread = base / ".pair/threads/t1"
        thread.mkdir(parents=True)
        (thread / "meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "open",
            "created_ms": 1}))
        self.assert_plan_stays_closed(base)

    def test_a_stale_plan_record_never_reopens_the_plan(self):
        base = self.pair_base("plan")
        (base / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        self.assert_plan_stays_closed(base)
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.assert_plan_stays_closed(base, "--single")

    def test_reviews_reopens_the_plan_in_both_records(self):
        base = self.pair_base("impl")
        (base / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.fresh(base, "--then", "reviews")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.cfg()["stage"], "plan")
        self.assertEqual(self.single()["stage"], "plan")
        self.assertEqual(self.run_pair("plan-open", "--base", str(base)).returncode, 0)
        # the reworked plan is approved again: back to IMPL
        self.sessions({"id": NEW_SID, "name": "ABC-1 thing", "foreground": ["claude"],
                       "hasSplit": True, "splitForegroundShell": "zsh",
                       "splitForeground": ["opencode"]})
        self.assertEqual(self.fresh(base, "--then", "impl").returncode, 0)
        self.assertEqual(self.cfg()["stage"], "impl")
        self.assertEqual(self.run_pair("plan-open", "--base", str(base)).returncode, 1)

    def test_reviews_reopens_a_single_session_beside_an_impl_pair(self):
        base = self.pair_base("impl")
        (base / ".task-stage").write_text(json.dumps({
            "stage": "impl", "claude_session": OTHER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        r = self.fresh(base, "--single", "--then", "reviews")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.single()["stage"], "plan")
        self.assertEqual(self.cfg()["stage"], "plan")
        self.assertIn("--model claude-opus-5-5 --effort high", self.new_commands()[-1])

    def test_reviews_is_refused_before_any_change_while_a_companion_is_open(self):
        base = self.pair_base("impl")
        (base / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        self.sessions({"id": "OLD-1", "name": "ABC-1 thing", "foreground": ["claude"]},
                      {"id": "C-1", "name": "test core ABC-1", "parent": "OLD-1"})
        records = [base / ".pair/config.json", base / ".task-stage"]
        before = [p.read_bytes() for p in records]
        r = self.fresh(base, "--then", "reviews")
        self.assertEqual(r.returncode, 5, r.stderr)
        self.assertEqual([p.read_bytes() for p in records], before)

    def test_a_task_never_on_impl_keeps_its_plan_stage(self):
        base = self.pair_base("plan")
        self.assertEqual(json.loads(self.stage(base, "plan").stdout),
                         {"stage": "plan", "changed": False})
        self.assertEqual(self.fresh(base).returncode, 0)
        self.assertEqual(self.cfg()["stage"], "plan")

    def test_the_plan_discussion_has_no_restart(self):
        base = self.pair_base("plan")
        before = (base / ".pair/config.json").read_text()
        r = self.fresh(base, "--then", "plan")
        self.assertEqual(r.returncode, 2)
        self.assertIn("invalid choice", r.stderr)
        self.assertEqual((base / ".pair/config.json").read_text(), before)
        self.assertEqual(self.agterm_calls(), [])

    def test_fresh_on_a_single_session_beside_an_impl_pair_stays_impl(self):
        base = self.pair_base("impl")
        (base / ".task-stage").write_text(json.dumps({
            "claude_session": OTHER_ID,
            "launcher": {"script": str(self.launcher), "branch": "abc-1-thing"}}))
        self.env["AGTERM_SESSION_ID"] = "OLD-1"
        self.assertEqual(self.fresh(base, "--single").returncode, 0)
        self.assertEqual(self.single()["stage"], "impl")
        self.assertIn("--effort medium", self.new_commands()[-1])

    def test_a_stale_record_starts_on_the_impl_models(self):
        base = self.pair_base("plan")
        (base / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.run_pair("claude-args", "--base", str(base))
        self.assertIn("--effort medium", r.stdout)
        self.assertEqual(self.cfg()["stage"], "impl")

    def test_a_pair_turned_into_a_single_session_keeps_impl(self):
        base = self.pair_base("impl")
        r = self.run_pair("claude-args", "--base", str(base), "--single")
        self.assertIn("--effort medium", r.stdout)
        self.assertEqual(self.single()["stage"], "impl")

    def test_a_reopened_pair_takes_impl_from_the_single_record(self):
        base = self.pair_base("plan")
        (base / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.run_pair("init", "--base", str(base), "--writer", "claude")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.cfg()["stage"], "impl")

    def test_plan_open_is_exit_1_only_on_impl(self):
        def plan_open():
            return self.run_pair("plan-open", "--base", str(self.base_dir))
        self.assertEqual(plan_open().returncode, 0)
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "plan"}))
        self.assertEqual(plan_open().returncode, 0)
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = plan_open()
        self.assertEqual(r.returncode, 1)
        self.assertIn("one-way", r.stderr)
        (self.base_dir / ".task-stage").unlink()
        self.pair_base("impl")
        self.assertEqual(plan_open().returncode, 1)

    def script(self, name, *args, **env):
        return subprocess.run(["bash", str(REVIEW_SCRIPTS / name), *args], capture_output=True, text=True,
                              cwd=self.base_dir, timeout=60,
                              env={k: v for k, v in {**os.environ, **env}.items()
                                   if not k.startswith("AGTERM")})

    def test_the_plan_gate_scripts_refuse_on_impl_and_run_on_plan(self):
        plan = self.base_dir / "PLAN.md"
        plan.write_text("# Plan\n")
        record = self.base_dir / ".task-stage"
        record.write_text(json.dumps({"stage": "plan"}))
        for args in (("plan-delta",), ("plan-save",)):
            self.assertEqual(self.script("review-snapshot.sh", *args).returncode, 0, args)
        gate = ("plannotator-session.sh", "annotate", "PLAN.md", "--gate")
        self.assertEqual(self.script(*gate, PLANNOTATOR="/usr/bin/true").returncode, 0)
        shutil.rmtree(self.base_dir / ".scratch")
        record.write_text(json.dumps({"stage": "impl"}))
        for args in (("plan-delta",), ("plan-save",)):
            r = self.script("review-snapshot.sh", *args)
            self.assertEqual(r.returncode, 1, args)
            self.assertIn("one-way", r.stderr)
        for path in ("PLAN.md", "./PLAN.md", str(plan)):
            r = self.script("plannotator-session.sh", "annotate", path,
                            PLANNOTATOR="/usr/bin/true")
            self.assertEqual(r.returncode, 1, path)
            self.assertIn("one-way", r.stderr)
        self.assertFalse((self.base_dir / ".scratch/plan-review").exists())
        self.assertFalse((self.base_dir / ".scratch/plannotator.lock").exists())
        r = self.script("plannotator-session.sh", "annotate", ".scratch/decisions-review.md",
                        PLANNOTATOR="/usr/bin/true")
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_the_hook_line_on_impl_closes_the_plan_gate(self):
        base = self.pair_base("impl")
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "add wildcards", "session_id": WRITER_ID}))
        self.assertIn("TASK STAGE: IMPL", r.stdout)
        self.assertIn("Plan gate closed", r.stdout)
        self.assertIn("all feedback is implementation work", r.stdout)
        self.assertIn("user plan edits: in PLAN.md", r.stdout)

    def test_the_hook_line_on_plan_stays_short(self):
        base = self.pair_base("plan")
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "drop step 3", "session_id": WRITER_ID}))
        self.assertIn("TASK STAGE: PLAN (SKILL.md, Stages).", r.stdout)
        self.assertNotIn("Plan gate closed", r.stdout)

    def test_the_hook_line_takes_impl_from_a_stale_record(self):
        base = self.pair_base("plan")
        (base / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "go on", "session_id": WRITER_ID}))
        self.assertIn("TASK STAGE: IMPL", r.stdout)
        self.assertEqual(self.cfg()["stage"], "impl")

    def test_fresh_skips_the_backlog_so_the_new_agents_never_get_it(self):
        base = self.pair_base("plan")
        queue_record(base, "reviewer", "writer", "old")
        queue_record(base, "writer", "reviewer", "QUESTION: old")
        self.assertEqual(self.run_pair("send", "--base", str(base), "--to", "reviewer",
                                       "--stdin", stdin="FYI: running fresh").returncode, 0)
        self.assertIn("pending", bus_state(base))
        r = self.fresh(base, "--then", "impl")
        self.assertEqual(r.returncode, 0, r.stderr)
        # launch flushes an unread OpenCode backlog after the brief: nothing was left
        self.assertEqual(self.stub.prompts(),
                         [{"text": (base / ".pair/reviewer-brief.txt").read_text()}])
        for role in ("writer", "reviewer"):
            self.assertEqual(unread(base, role), [])
        self.assertEqual(held(base, "reviewer"), [])
        self.assertNotIn("pending", bus_state(base))
        self.assertEqual([m["b"] for m in journal(base)], ["old", "QUESTION: old"])

    def test_the_reviewer_process_is_the_terminal_of_its_session(self):
        sys.path.insert(0, str(HERE))
        import pair
        cfg = {"roles": {"reviewer": {"kind": "opencode"}}, "opencode": {"session": "ses_r"}}
        self.assertTrue(pair.is_reviewer_process(
            self.base_dir, cfg, "opencode --auto --session ses_r --prompt x"))
        self.assertTrue(pair.is_reviewer_process(self.base_dir, cfg, "opencode --auto --session ses_r"))
        for command in ("opencode --auto --session ses_other", "tail --session ses_r",
                        "opencode --auto --session ses_r2"):
            self.assertFalse(pair.is_reviewer_process(self.base_dir, cfg, command), command)
        cfg["opencode"]["session"] = None
        self.assertFalse(pair.is_reviewer_process(self.base_dir, cfg, "opencode --auto"))

    def test_claude_reviewer_launch_and_restart_use_the_stage_flags(self):
        base = self.pair_base("plan", writer="opencode")
        cfg = self.cfg()
        cfg["claude_session"] = {}
        self.write_cfg(cfg)
        r = self.run_pair("launch", "--base", str(base), "--session", NEW_SID,
                          "--wait-seconds", "2")
        self.assertEqual(r.returncode, 0, r.stderr)
        sid = self.cfg()["claude_session"]["reviewer"]
        start = (base / ".pair/reviewer-start.sh").read_text()
        self.assertIn(f"--session-id {sid} --model claude-opus-5-5 --effort high ", start)
        self.transcript(sid)
        r = self.run_pair("restart-reviewer", "--base", str(base), "--wait-seconds", "0.5")
        self.assertEqual(r.returncode, 0, r.stderr)
        start = (base / ".pair/reviewer-start.sh").read_text()
        self.assertIn(f"--resume {sid} --model claude-opus-5-5 --effort high ", start)

    def test_claude_args_resume_id_records_the_running_conversation(self):
        make_base(self.base_dir, writer="claude", stage="plan")
        self.transcript(WRITER_ID)
        r = self.run_pair("claude-args", "--base", str(self.base_dir), "--resume-id", WRITER_ID)
        self.assertEqual(r.stdout.strip(), f"--resume {WRITER_ID} --model claude-opus-5-5 --effort high")
        self.assertEqual(self.cfg()["claude_session"]["writer"], WRITER_ID)
        r = self.run_pair("claude-args", "--base", str(self.base_dir), "--resume-id", "nope")
        self.assertEqual(r.returncode, 1)


class HeldFyiTests(PairTestCase):
    """An FYI needs no reply: it waits and goes out with the next message, as one."""

    def send(self, base, to, body):
        return self.run_pair("send", "--base", str(base), "--to", to, "--stdin", stdin=body)

    def test_fyi_answered_is_refused_and_answered_alone_goes_out(self):
        base = make_base(self.base_dir, writer="opencode")
        r = self.send(base, "reviewer", "FYI: answered: user asked x -> y")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("answer the user in chat first", r.stderr)
        r = self.send(base, "reviewer", "FYI: answered alone: user asked x -> y")
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_fyis_wait_and_go_out_as_one_message_with_the_next_other_message(self):
        base = make_base(self.base_dir, writer="opencode")
        (base / ".pair" / "waiter-reviewer.pid").write_text(f"{os.getpid()}\n")
        for body in ("FYI: step 1 typed", "FYI: step 2 typed"):
            r = self.send(base, "reviewer", body)
            self.assertEqual(r.returncode, 0, r.stderr)
            self.assertEqual(json.loads(r.stdout), {"sent": None, "delivered": False,
                                                    "held": True})
        self.assertEqual(journal(base), [])
        self.assertEqual(held(base, "reviewer"), ["FYI: step 1 typed", "FYI: step 2 typed"])
        r = self.send(base, "reviewer", "DECISION: retry policy")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("wait", "--base", str(base), "--role", "reviewer", "--timeout", "5")
        self.assertIn("PAIR MESSAGES for the reviewer (2):\n"
                      "[pair#1 writer] FYI: step 1 typed\nFYI: step 2 typed\n"
                      "[pair#2 writer] DECISION: retry policy", r.stdout)
        self.assertEqual(held(base, "reviewer"), [])

    def test_a_full_batch_goes_to_opencode_as_one_prompt(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        self.env["PAIR_FYI_BATCH"] = "2"
        self.assertEqual(self.send(base, "reviewer", "FYI: a").returncode, 0)
        self.assertEqual(stub.prompts(), [])
        r = self.send(base, "reviewer", "FYI: b")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([p["text"] for p in stub.prompts()],
                         ["[pair#1 writer] FYI: a\nFYI: b"])

    def test_idle_releases_the_held_fyis_and_a_user_message_does_not(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        self.send(base, "reviewer", "FYI: before the user")
        r = self.run_pair("user-prompt", "--base", str(base), "--role", "writer",
                          stdin=json.dumps({"prompt": "go on"}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(stub.prompts(), [])
        self.send(base, "reviewer", "FYI: last one")
        r = self.run_pair("idle", "--base", str(base), "--role", "writer")
        self.assertEqual(r.returncode, 0, r.stderr)
        text = stub.prompts()[-1]["text"]
        self.assertIn("FYI: before the user", text)
        self.assertIn("FYI: last one", text)

    def test_flush_releases_the_held_fyis(self):
        stub = self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        self.send(base, "reviewer", "FYI: pending")
        r = self.run_pair("flush", "--base", str(base), "--to", "reviewer")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([p["text"] for p in stub.prompts()],
                         ["[pair#1 writer] FYI: pending"])


class EditGuardTests(PairTestCase):
    """The writer's PreToolUse hook: no edit to a file whose decision is still open."""

    def setUp(self):
        super().setUp()
        self.base = make_base(self.base_dir, writer="claude")

    def thread(self, tid, files, status):
        path = self.base / ".pair/threads" / tid
        path.mkdir(parents=True)
        (path / "meta.json").write_text(json.dumps(
            {"id": tid, "topic": f"topic {tid}", "files": files, "status": status,
             "created_ms": 0}))

    def guard(self, file_path, tool="Edit"):
        r = self.run_pair("edit-guard", "--base", str(self.base), "--role", "writer",
                          stdin=json.dumps({"tool_name": tool, "cwd": str(self.base),
                                            "tool_input": {"file_path": file_path}}))
        self.assertEqual(r.returncode, 0, r.stderr)
        return json.loads(r.stdout)["hookSpecificOutput"] if r.stdout.strip() else None

    def test_a_file_or_directory_of_an_open_thread_is_denied(self):
        self.thread("t1", ["svc/a.go"], "open")
        self.thread("t2", ["pkg/"], "open")
        for target in ("svc/a.go", str(self.base / "svc/a.go"), "pkg/new/b.go"):
            with self.subTest(target=target):
                out = self.guard(target)
                self.assertEqual(out["permissionDecision"], "deny")
                self.assertIn("still open", out["permissionDecisionReason"])

    def test_agreed_closed_unrelated_outside_and_pair_files_pass(self):
        self.thread("t1", ["svc/a.go"], "agreed")
        self.thread("t2", ["svc/b.go"], "closed")
        self.thread("t3", ["svc/c.go"], "open")
        for target in ("svc/a.go", "svc/b.go", "svc/d.go", str(self.root / "elsewhere.go"),
                       ".pair/files/view-x-writer.md"):
            with self.subTest(target=target):
                self.assertIsNone(self.guard(target))

    def test_plan_md_at_the_base_passes_in_both_stages(self):
        for stage in ("plan", "impl"):
            make_base(self.base_dir, writer="claude", stage=stage)
            for target in ("PLAN.md", str(self.base / "PLAN.md")):
                with self.subTest(stage=stage, target=target):
                    self.assertIsNone(self.guard(target, tool="Write"))

    def test_bad_input_never_blocks(self):
        r = self.run_pair("edit-guard", "--base", str(self.base), "--role", "writer",
                          stdin="not json")
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_only_the_writer_gets_the_hook(self):
        sys.path.insert(0, str(HERE))
        import pair
        self.assertIn("PreToolUse", pair.claude_settings(self.base, "writer")["hooks"])
        self.assertNotIn("PreToolUse", pair.claude_settings(self.base, "reviewer")["hooks"])


class DecisionLogTests(PairTestCase):
    def test_settled_threads_and_main_channel_decisions_go_to_one_log(self):
        self.serve_opencode()
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("thread", "open", "--base", str(base), "--topic", "retry",
                          "--files", "a.go", "--stdin", stdin="DECISION: retry policy")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("thread", "close", "--base", str(base), "--id", "t1", "--status",
                          "agreed", "--stdin", stdin="Retry 3 times in a.go Fetch.")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("thread", "close", "--base", str(base), "--id", "t1", "--status",
                          "closed")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("decided", "--base", str(base), "--topic", "cache key", "--stdin",
                          stdin="Key on tenant and id.")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((base / ".pair/decisions.md").read_text(),
                         "## t1 agreed: retry [a.go]\n\nRetry 3 times in a.go Fetch.\n"
                         "- messages: pair#1–pair#1 in .pair/bus.jsonl\n\n"
                         "## main: cache key\n\nKey on tenant and id.\n\n")

    def test_user_decided_works_in_a_single_session(self):
        date = time.strftime("%Y-%m-%d")
        for words in ("Use a wildcard for the name.", "  Keep tags as an array.\n"):
            r = self.run_pair("user-decided", "--base", str(self.base_dir), "--stdin", stdin=words)
            self.assertEqual(r.returncode, 0, r.stderr)
        self.assertFalse((self.base_dir / ".pair").exists())
        self.assertEqual((self.base_dir / ".task-user-decisions.md").read_text(),
                         f"### {date}\n\nUse a wildcard for the name.\n\n"
                         f"### {date}\n\nKeep tags as an array.\n\n")

    def test_user_decided_keeps_long_words_whole(self):
        words = "x" * 5000
        r = self.run_pair("user-decided", "--base", str(self.base_dir), "--stdin", stdin=words)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn(words, (self.base_dir / ".task-user-decisions.md").read_text())

    def test_user_decided_refuses_empty_words(self):
        r = self.run_pair("user-decided", "--base", str(self.base_dir), "--stdin", stdin=" \n")
        self.assertEqual(r.returncode, 1)
        self.assertFalse((self.base_dir / ".task-user-decisions.md").exists())

    def test_user_decided_stays_out_of_git(self):
        subprocess.run(["git", "init", "-q", str(self.base_dir)], check=True)
        r = self.run_pair("user-decided", "--base", str(self.base_dir), "--stdin", stdin="Yes.")
        self.assertEqual(r.returncode, 0, r.stderr)
        status = subprocess.run(["git", "-C", str(self.base_dir), "status", "--porcelain"],
                                capture_output=True, text=True, check=True)
        self.assertEqual(status.stdout, "")


PLAN_TEXT = ("# Plan\n\n## Not requested\n\nnone\n\n## Q&A\n\n"
             "## Decisions\n\n### U99 — scope (2026-01-01)\n\n"
             "- asked: 2026-01-01 (chat): “keep x”\n- decided: I decided to keep x.\n"
             "- done: not done yet: S1\n\n"
             "### D1 — planner choice (2026-01-01, PLAN, main)\n\nx\n\n"
             "### t98 agreed: cache [a.go]\n\ny\n\n"
             "## Steps\n\n```\n## not a heading\n```\n")


class ReviewLedgerTests(PairTestCase):
    """The reviewer logs what it checked; the writer's final check and the retro read it."""

    def setUp(self):
        super().setUp()
        self.base = make_base(self.base_dir, writer="claude")

    def reviewed(self, body):
        return self.run_pair("reviewed", "--base", str(self.base), "--stdin", stdin=body)

    def scorecard(self):
        r = self.run_pair("scorecard", "--base", str(self.base))
        self.assertEqual(r.returncode, 0, r.stderr)
        return json.loads(r.stdout)

    def test_an_entry_without_files_or_checked_is_refused(self):
        for body in ("checked: correctness", "files: a.go"):
            r = self.reviewed(body)
            self.assertEqual(r.returncode, 1)
            self.assertIn("'files:' line and a 'checked:' line", r.stderr)
        self.assertFalse((self.base / ".pair/review-ledger.md").exists())

    def test_entries_are_numbered_count_findings_and_send_nothing(self):
        first = json.loads(self.reviewed("files: a.go\nchecked: correctness").stdout)
        second = json.loads(self.reviewed(
            "files: b.go\nchecked: tests\n- P1 b.go:3 — no test — grep — add one\n"
            "- P2 b.go:9 — name — line 9 — rename").stdout)
        self.assertEqual(first["id"], "R1")
        self.assertEqual((second["id"], second["findings"]), ("R2", {"P0": 0, "P1": 1, "P2": 1}))
        self.assertEqual(journal(self.base), [])

    def test_the_scorecard_counts_the_review_and_lists_landed_files_never_reviewed(self):
        queue_record(self.base, "writer", "reviewer", "LANDED: repo/svc/a.go, repo/svc/b.go")
        queue_record(self.base, "reviewer", "writer", "STOP: P1 repo/svc/a.go:4 — nil")
        queue_record(self.base, "reviewer", "writer", "COUNTER: keep the index")
        queue_record(self.base, "writer", "reviewer", "AGREE: taking your amended merge")
        r = self.run_pair("send", "--base", str(self.base), "--to", "reviewer", "--stdin",
                          stdin="LANDED: repo/svc/c.go")
        self.assertEqual(json.loads(r.stdout)["held"], True)
        self.reviewed("files: svc/a.go\nchecked: correctness\n- P1 svc/a.go:4 — nil — x — y")
        (self.base / ".pair/files").mkdir()
        (self.base / ".pair/files/premortem.md").write_text("S1: a month boundary\n")
        (self.base / ".pair/decisions.md").write_text("## t1 agreed: x\n\nx\n\n## t2 disputed: y\n\ny\n\n")
        card = self.scorecard()
        self.assertEqual((card["stops"], card["counters"], card["reviewer_merges_taken"]), (1, 1, 1))
        self.assertEqual((card["landed_files"], card["unreviewed"]),
                         (3, ["repo/svc/b.go", "repo/svc/c.go"]))
        self.assertEqual(card["ledger"], {"entries": 1, "findings": {"P0": 0, "P1": 1, "P2": 0}})
        self.assertEqual(card["decisions"], {"agreed": 1, "disputed": 1, "closed": 0})
        self.assertTrue(card["premortem"])

    def test_words_after_the_landed_files_are_no_files(self):
        # fails when the words an OpenCode writer types after its LANDED files count as files
        (self.base / "Makefile").write_text("")
        queue_record(self.base, "writer", "reviewer",
                     "LANDED: svc/a.go, Makefile (steps 1-3; withdraw, transfer and tests)")
        card = self.scorecard()
        self.assertEqual((card["landed_files"], card["unreviewed"]), (2, ["Makefile", "svc/a.go"]))

    def test_a_landed_path_with_spaces_stays_whole(self):
        # fails when `docs/01. general.md` is cut at its first space into `docs/01.`
        (self.base / "docs").mkdir()
        (self.base / "docs/01. general.md").write_text("")
        queue_record(self.base, "writer", "reviewer", "LANDED: docs/01. general.md")
        card = self.scorecard()
        self.assertEqual(card["unreviewed"], ["docs/01. general.md"])

    def test_generated_files_and_a_reviewed_module_go_mod_are_not_unreviewed(self):
        queue_record(self.base, "writer", "reviewer",
                     "LANDED: repo/go.mod, repo/go.sum, repo/svc/a.go, repo/api/x.pb.go, other/go.mod")
        self.reviewed("files: svc/a.go\nchecked: correctness")
        card = self.scorecard()
        self.assertEqual((card["landed_files"], card["unreviewed"]), (5, ["other/go.mod"]))

    def test_end_archives_the_scorecard_in_the_workspace_folder(self):
        (self.root / ".workspace").mkdir(mode=0o700)
        self.reviewed("files: a.go\nchecked: correctness")
        r = self.run_pair("end", "--base", str(self.base))
        archive = self.root / ".workspace/pair-scorecards.jsonl"
        self.assertEqual(json.loads(r.stdout)["scorecard_archived"], str(archive.resolve()))
        self.assertEqual(stat.S_IMODE(archive.stat().st_mode), 0o600)
        card = json.loads(archive.read_text())
        self.assertEqual((card["task"], card["ledger"]["entries"]), ("wt", 1))
        self.assertIn("ended", card)

    def test_the_reviewer_brief_names_the_rubric_and_the_ledger_and_the_writer_brief_does_not(self):
        import pair
        cfg = json.loads((self.base / ".pair/config.json").read_text())
        reviewer = pair.brief(self.base, cfg, "reviewer")
        self.assertIn("pair-reviewer.md", reviewer)
        self.assertIn("reviewed --base", reviewer)
        self.assertNotIn("pair-reviewer.md", pair.brief(self.base, cfg, "writer"))


class PlanLogTests(PairTestCase):
    """Q&A and model decisions: the task logs in every stage, never PLAN.md (SKILL.md, Q&A log)."""

    def plan(self, text=PLAN_TEXT):
        (self.base_dir / "PLAN.md").write_text(text)

    def qa(self, topic, body):
        return self.run_pair("qa", "--base", str(self.base_dir), "--topic", topic, "--stdin",
                             stdin=body)

    def test_qa_on_plan_goes_to_the_task_log_before_and_after_plan_md_exists(self):
        date = time.strftime("%Y-%m-%d")
        r = self.qa("scope", "- question: why?\n- answer: because")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["logged"], str((self.base_dir / ".task-qa.md").resolve()))
        self.plan()
        r = self.qa("retry", "- question: how many?\n- writer: 3\n- reviewer: 5\n"
                             "- merged: 3\n- result: agreed")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base_dir / ".task-qa.md").read_text(),
                         f"### Q1 — scope ({date}, PLAN)\n\n- question: why?\n"
                         f"- answer: because\n\n### Q2 — retry ({date}, PLAN)\n\n"
                         "- question: how many?\n- writer: 3\n- reviewer: 5\n- merged: 3\n"
                         "- result: agreed\n\n")
        self.assertEqual((self.base_dir / "PLAN.md").read_text(), PLAN_TEXT)
        self.assertFalse((self.base_dir / ".scratch/plan-log-pending.json").exists())

    def test_qa_on_impl_goes_to_the_task_log_and_continues_the_numbers(self):
        self.plan(PLAN_TEXT.replace("## Q&A\n\n", "## Q&A\n\n### Q1 — old (2026-01-01, PLAN)\n\nx\n\n"))
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.qa("rename", "- question: ok?\n- answer: yes")
        self.assertEqual(r.returncode, 0, r.stderr)
        date = time.strftime("%Y-%m-%d")
        self.assertEqual((self.base_dir / ".task-qa.md").read_text(),
                         f"### Q2 — rename ({date}, IMPL)\n\n- question: ok?\n- answer: yes\n\n")
        self.assertNotIn("rename", (self.base_dir / "PLAN.md").read_text())

    def test_model_decided_goes_to_the_task_log_in_both_stages_above_reviews(self):
        self.plan()
        date = time.strftime("%Y-%m-%d")
        (self.base_dir / ".task-decisions.md").write_text(
            "## Reviews\n\n- 2026-01-01 — D1 — kept\n")
        r = self.run_pair("model-decided", "--base", str(self.base_dir), "--topic", "cache",
                          "--by", "main", "--stdin",
                          stdin="- decided: I decided to use lru\n- done: not done yet")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base_dir / "PLAN.md").read_text(), PLAN_TEXT)
        (self.base_dir / ".task-stage").write_text(json.dumps({"stage": "impl"}))
        r = self.run_pair("model-decided", "--base", str(self.base_dir), "--topic", "retry",
                          "--by", "fixer", "--stdin",
                          stdin="- decided: retry 3 times\n- done: fetch.go:Fetch")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((self.base_dir / ".task-decisions.md").read_text(),
                         f"### D2 — cache ({date}, PLAN, main)\n\n- decided: I decided to use lru\n"
                         "- done: not done yet\n\n"
                         f"### D3 — retry ({date}, IMPL, fixer)\n\n- decided: retry 3 times\n"
                         "- done: fetch.go:Fetch\n\n"
                         "## Reviews\n\n- 2026-01-01 — D1 — kept\n")
        self.assertEqual((self.base_dir / "PLAN.md").read_text(), PLAN_TEXT)

    def test_appendix_ids_continue_question_and_decision_numbers(self):
        text = ("# Plan\n\n## Open questions\n\n### Q3 — still open\n\n"
                "## Appendix\n\n### Q&A\n\n<details>\n<summary>Q&A history</summary>\n\n"
                "#### Q7 — answered\n\n- question: why?\n- answer: because\n\n</details>\n\n"
                "### Decisions\n\n<details>\n<summary>Decision history</summary>\n\n"
                "#### D5 — choice\n\n- decided: keep it\n\n</details>\n")
        self.plan(text)
        r = self.qa("next", "- question: next?\n- answer: yes")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("model-decided", "--base", str(self.base_dir), "--topic", "next",
                          "--by", "main", "--stdin", stdin="- decided: use the existing path")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("### Q8 — next", (self.base_dir / ".task-qa.md").read_text())
        self.assertIn("### D6 — next", (self.base_dir / ".task-decisions.md").read_text())
        self.assertEqual((self.base_dir / "PLAN.md").read_text(), text)

    def test_a_pair_decision_on_plan_stays_out_of_plan_md(self):
        self.serve_opencode()
        base = make_base(self.base_dir, writer="claude", stage="plan")
        self.plan()
        r = self.run_pair("decided", "--base", str(base), "--topic", "cache key", "--stdin",
                          stdin="- decided: key on tenant and id\n- done: not done yet")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((base / "PLAN.md").read_text(), PLAN_TEXT)
        self.assertEqual((base / ".pair/decisions.md").read_text(),
                         "## main: cache key\n\n- decided: key on tenant and id\n- done: not done yet\n\n")
        self.assertFalse((base / ".scratch/plan-log-pending.json").exists())

    def hold(self):
        (self.base_dir / ".scratch").mkdir(exist_ok=True)
        (self.base_dir / ".scratch/plan-log-pending.json").write_text(json.dumps([
            {"kind": "qa", "entry": "### Q1 — retry\n\nheld question", "mirror": False},
            {"kind": "decision", "entry": "### main: cache\n\nmirrored", "mirror": True},
            {"kind": "decision", "entry": "### D2 — cache\n\nsingle", "mirror": False}]))

    def test_plan_log_flush_moves_held_entries_to_the_task_logs(self):
        self.plan()
        self.hold()
        r = self.run_pair("plan-log-flush", "--base", str(self.base_dir))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout), {"written": 2, "held": 0})
        self.assertEqual((self.base_dir / ".task-qa.md").read_text(),
                         "### Q1 — retry\n\nheld question\n\n")
        self.assertEqual((self.base_dir / ".task-decisions.md").read_text(),
                         "### D2 — cache\n\nsingle\n\n")
        self.assertFalse((self.base_dir / ".scratch/plan-log-pending.json").exists())
        self.assertEqual((self.base_dir / "PLAN.md").read_text(), PLAN_TEXT)
        r = self.run_pair("plan-log-flush", "--base", str(self.base_dir))
        self.assertEqual(json.loads(r.stdout), {"written": 0, "held": 0})

    def test_a_new_entry_goes_after_the_held_ones_with_the_next_number(self):
        self.hold()
        r = self.qa("scope", "body")
        self.assertEqual(r.returncode, 0, r.stderr)
        text = (self.base_dir / ".task-qa.md").read_text()
        self.assertTrue(text.startswith("### Q1 — retry\n\nheld question\n\n### Q2 — scope ("),
                        text)
        self.assertFalse((self.base_dir / ".scratch/plan-log-pending.json").exists())

    def test_qa_refuses_an_empty_entry(self):
        self.plan()
        r = self.qa("scope", " \n")
        self.assertEqual(r.returncode, 1)
        self.assertEqual((self.base_dir / "PLAN.md").read_text(), PLAN_TEXT)
        self.assertFalse((self.base_dir / ".task-qa.md").exists())


class LandedTests(PairTestCase):
    """The writer's PostToolUse guard holds LANDED: <file> for the reviewer after each edit."""

    def setUp(self):
        super().setUp()
        self.stub = self.serve_opencode()
        self.base = make_base(self.base_dir, writer="claude")
        (self.base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")

    def edit(self, path, tool="Edit", **extra):
        key = "notebook_path" if tool == "NotebookEdit" else "file_path"
        payload = {"hook_event_name": "PostToolUse", "tool_name": tool,
                   "tool_input": {key: str(path)}, **extra}
        r = self.run_pair("guard", "--base", str(self.base), "--role", "writer",
                          stdin=json.dumps(payload))
        self.assertEqual(r.returncode, 0, r.stderr)
        return r

    def test_an_edit_in_the_base_holds_landed_for_the_reviewer(self):
        r = self.edit(self.base / "svc/a.go")
        self.edit(self.base / "nb/x.ipynb", tool="NotebookEdit")
        self.assertEqual(r.stdout, "")
        self.assertEqual(held(self.base, "reviewer"), ["LANDED: svc/a.go", "LANDED: nb/x.ipynb"])
        self.assertEqual(self.stub.prompts(), [])

    def test_pair_scratch_and_outside_edits_and_other_tools_land_nothing(self):
        for path in (self.base / ".pair/files/view.md", self.base / ".scratch/notes.md",
                     self.root / "elsewhere.go"):
            self.edit(path)
        self.edit(self.base / "svc/a.go", tool="Read")
        self.assertEqual(held(self.base, "reviewer"), [])

    def test_a_subagent_edit_lands_too(self):
        r = self.edit(self.base / "svc/a.go", tool="Write", agent_id="a1b2")
        self.assertEqual(r.stdout, "")
        self.assertEqual(held(self.base, "reviewer"), ["LANDED: svc/a.go"])

    def test_two_edits_of_one_file_count_once_toward_the_batch(self):
        self.env["PAIR_FYI_BATCH"] = "2"
        self.edit(self.base / "svc/a.go")
        self.edit(self.base / "svc/a.go")
        self.assertEqual(self.stub.prompts(), [])
        self.edit(self.base / "svc/b.go")
        self.assertEqual(len(self.stub.prompts()), 1)
        self.assertEqual(held(self.base, "reviewer"), [])

    def test_the_release_merges_the_landed_files_into_one_line_after_the_other_fyis(self):
        self.env["PAIR_FYI_BATCH"] = "3"
        self.edit(self.base / "svc/a.go")
        r = self.run_pair("send", "--base", str(self.base), "--to", "reviewer", "--stdin",
                          stdin="FYI: tests pass")
        self.assertTrue(json.loads(r.stdout)["held"])
        self.edit(self.base / "svc/a.go")
        self.edit(self.base / "svc/b.go")
        self.assertEqual([p["text"] for p in self.stub.prompts()],
                         ["[pair#1 writer] FYI: tests pass\nLANDED: svc/a.go, svc/b.go"])

    def repo(self, name="svc"):
        repo = self.base / name
        repo.mkdir(parents=True, exist_ok=True)
        subprocess.run(["git", "init", "-q", str(repo)], check=True)
        return repo

    def shell(self):
        payload = {"hook_event_name": "PostToolUse", "tool_name": "Bash",
                   "tool_input": {"command": "sed -i '' s/a/b/ svc/a.go"}}
        r = self.run_pair("guard", "--base", str(self.base), "--role", "writer",
                          stdin=json.dumps(payload))
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_a_file_changed_from_the_shell_lands_after_the_baseline(self):
        repo = self.repo()
        (repo / "old.go").write_text("before the task\n")
        self.shell()  # the first scan records the baseline only
        self.assertEqual(held(self.base, "reviewer"), [])
        (repo / "a.go").write_text("package a\n")
        (repo / "old.go").unlink()
        self.shell()
        self.assertEqual(held(self.base, "reviewer"), ["LANDED: svc/a.go, svc/old.go"])
        self.shell()  # nothing new changed
        self.assertEqual(held(self.base, "reviewer"), ["LANDED: svc/a.go, svc/old.go"])

    def test_an_edit_in_a_repo_lands_once(self):
        repo = self.repo()
        self.shell()
        (repo / "a.go").write_text("package a\n")
        self.edit(repo / "a.go")
        self.assertEqual(held(self.base, "reviewer"), ["LANDED: svc/a.go"])

    def test_the_stop_of_the_turn_sends_what_was_held(self):
        self.edit(self.base / "svc/a.go")
        r = self.run_pair("guard", "--base", str(self.base), "--role", "writer",
                          stdin=json.dumps({"hook_event_name": "Stop"}))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(held(self.base, "reviewer"), [])
        self.assertEqual([p["text"] for p in self.stub.prompts()], ["[pair#1 writer] LANDED: svc/a.go"])

    def test_the_hook_that_delivers_a_full_batch_keeps_its_stdout_empty(self):
        self.env["PAIR_FYI_BATCH"] = "1"
        r = self.edit(self.base / "svc/a.go")
        self.assertEqual(len(self.stub.prompts()), 1)
        self.assertEqual(r.stdout, "")


class PendingTests(PairTestCase):
    """A writer message that asks the reviewer something waits for its reply."""

    def setUp(self):
        super().setUp()
        self.stub = self.serve_opencode()
        self.base = make_base(self.base_dir, writer="claude")
        (self.base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")

    def send(self, to, body):
        r = self.run_pair("send", "--base", str(self.base), "--to", to, "--stdin", stdin=body)
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_a_writer_question_is_pending_and_status_shows_it(self):
        self.send("reviewer", "QUESTION: retry 3 or 5 times?")
        self.assertEqual(bus_state(self.base)["pending"], {"id": 1, "kind": "QUESTION", "idle": 0})
        out = json.loads(self.run_pair("status", "--base", str(self.base)).stdout)
        self.assertEqual(out["pending"], {"id": 1, "kind": "QUESTION", "idle": 0})

    def test_a_reviewer_reply_clears_the_pending_message(self):
        self.send("reviewer", "QUESTION: retry 3 or 5 times?")
        self.send("writer", "COUNTER: 5, the upstream drops one in four")
        self.assertNotIn("pending", bus_state(self.base))

    def test_a_reviewer_answer_or_agree_clears_the_pending_message(self):
        for reply in ("ANSWER: 3", "AGREE: 3 holds, the caller retries too"):
            with self.subTest(reply=reply):
                self.send("reviewer", "QUESTION: retry 3 or 5 times?")
                self.send("writer", reply)
                self.assertNotIn("pending", bus_state(self.base))

    def test_a_reviewer_fyi_keeps_the_pending_message(self):
        self.send("reviewer", "QUESTION: retry 3 or 5 times?")
        self.send("writer", "FYI: still reading the client")
        self.run_pair("idle", "--base", str(self.base), "--role", "reviewer")  # releases it
        self.assertTrue(journal(self.base)[-1]["b"].startswith("FYI:"))
        self.assertEqual(bus_state(self.base)["pending"]["kind"], "QUESTION")

    def test_an_fyi_or_an_answer_of_the_writer_sets_no_pending(self):
        for body in ("FYI: tests pass", "ANSWER: the caller retries", "AGREE: fine"):
            self.send("reviewer", body)
        self.run_pair("flush", "--base", str(self.base), "--to", "reviewer")
        self.assertEqual(len(journal(self.base)), 3)
        self.assertNotIn("pending", bus_state(self.base))


class ProcessHealthTests(PairTestCase):
    """The writer's wait finds a Claude Code or Antigravity reviewer that is gone."""

    def setUp(self):
        super().setUp()
        self.base = make_base(self.base_dir, writer="claude", reviewer="antigravity")
        self.env["PAIR_PROCESS_CHECK_SECONDS"] = "0.1"
        self.env["PAIR_PROCESS_DOWN_CHECKS"] = "3"

    def test_a_gone_reviewer_with_a_pending_question_wakes_the_writer_with_a_down_note(self):
        r = self.run_pair("send", "--base", str(self.base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: retry 3 or 5 times?")
        # exit 3: no reviewer listens, so the message is queued; that is this case
        self.assertEqual(r.returncode, 3, r.stderr)
        proc = self.popen_pair("wait", "--base", str(self.base), "--role", "writer",
                               "--timeout", "10")
        out, _ = proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 0, out)
        self.assertIn("[pair#2 pair] DOWN: the reviewer is not running or not listening", out)
        self.assertIn(f"restart-reviewer --base {self.base.resolve()}", out)

    def test_a_gone_reviewer_with_nothing_pending_writes_no_note(self):
        proc = self.popen_pair("wait", "--base", str(self.base), "--role", "writer",
                               "--timeout", "1")
        proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 4)
        self.assertEqual(journal(self.base), [])


class ReviewerHealthTests(PairTestCase):
    """The writer's wait turns the OpenCode reviewer's events into notes while a reply is due."""

    def setUp(self):
        super().setUp()
        self.stub = self.serve_opencode()
        self.base = make_base(self.base_dir, writer="claude")
        self.env["PAIR_IDLE_GRACE_SECONDS"] = "0.2"

    def ask(self, body="QUESTION: retry 3 or 5 times?"):
        r = self.run_pair("send", "--base", str(self.base), "--to", "reviewer", "--stdin",
                          stdin=body)
        self.assertEqual(r.returncode, 0, r.stderr)

    def writer_wait(self, timeout="10"):
        opened = self.stub.opened
        proc = self.popen_pair("wait", "--base", str(self.base), "--role", "writer",
                               "--timeout", timeout)
        self.stub.wait_for_stream(opened + 1)
        return proc

    def idle_note(self):
        proc = self.writer_wait()
        self.stub.push_event(sse("session.execution.succeeded", "ses_test"))
        out, _ = proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 0, out)
        return out

    def test_an_idle_reviewer_with_a_pending_question_gets_the_writer_to_nudge_it(self):
        self.ask()
        out = self.idle_note()
        self.assertIn("[pair#2 pair] IDLE: the reviewer ended its turn without replying to "
                      "pair#1 (QUESTION). Nudge it once", out)

    def test_a_second_idle_turn_without_a_reply_says_to_restart_the_reviewer(self):
        self.ask()
        self.idle_note()
        self.ask("QUESTION: still waiting: 3 or 5?")
        out = self.idle_note()
        self.assertIn("[pair#4 pair] IDLE: the reviewer ended 2 turns without replying to "
                      "pair#3 (QUESTION)", out)
        self.assertIn(f"restart-reviewer --base {self.base.resolve()}", out)

    def test_an_idle_reviewer_with_nothing_pending_writes_no_note(self):
        proc = self.writer_wait(timeout="2")
        self.stub.push_event(sse("session.execution.succeeded", "ses_test"))
        proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 4)
        self.assertEqual(journal(self.base), [])

    def test_a_busy_reviewer_gets_no_idle_note(self):
        self.ask()
        self.stub.active = {"ses_test": {"type": "running"}}
        proc = self.writer_wait(timeout="2")
        self.stub.push_event(sse("session.execution.succeeded", "ses_test"))
        proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 4)
        self.assertEqual([r["from"] for r in journal(self.base)], ["writer"])

    def test_a_failed_reviewer_session_wakes_the_writer_with_an_error_note(self):
        self.ask()
        proc = self.writer_wait()
        self.stub.push_event(sse("session.execution.failed", "ses_test",
                                 error={"type": "provider.auth", "message": "bad key"}))
        out, _ = proc.communicate(timeout=15)
        self.assertEqual(proc.returncode, 0, out)
        self.assertIn("[pair#2 pair] ERROR: the reviewer session failed (provider.auth: "
                      "bad key). Run python3 ", out)
        self.assertIn("restart-reviewer", out)


FAKE_OPENCODE_EVENTS = """#!/bin/sh
case "$1 $2 $3" in
  "--version  ") echo 2.5.1 ;;
  "api POST /api/session/ses_test/prompt") echo '{"data":{"id":"msg_1","type":"user"}}' ;;
  "api GET /api/event")
    echo $$ > "$FAKE_EVENT_PID"
    printf 'data: {"type":"server.connected","data":{}}\\n\\n'
    printf ': heartbeat\\n\\n'
    printf 'data: {"type":"session.execution.failed","data":{"sessionID":"ses_test","error":{"type":"provider.auth","message":"bad key"}}}\\n\\n'
    exec sleep 60 ;;
  *) echo '{"data":{}}' ;;
esac
"""


class EventChildTests(PairTestCase):
    """The event stream of the shared server comes from an `opencode api` child."""

    def test_the_waiter_reads_the_cli_stream_and_kills_its_child_on_exit(self):
        bin_dir = self.root / "bin"
        bin_dir.mkdir()
        tool = bin_dir / "opencode"
        tool.write_text(FAKE_OPENCODE_EVENTS)
        tool.chmod(tool.stat().st_mode | stat.S_IEXEC)
        pid_file = self.root / "event.pid"
        self.env.update(PATH=f"{bin_dir}{os.pathsep}{os.environ['PATH']}",
                        FAKE_EVENT_PID=str(pid_file))
        del self.env["PAIR_OPENCODE_URL"]
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("send", "--base", str(base), "--to", "reviewer", "--stdin",
                          stdin="QUESTION: 3 or 5?")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_pair("wait", "--base", str(base), "--role", "writer", "--timeout", "10")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("ERROR: the reviewer session failed (provider.auth: bad key)", r.stdout)
        child = int(pid_file.read_text())
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            try:
                os.kill(child, 0)
            except ProcessLookupError:
                break
            time.sleep(0.1)
        else:
            os.kill(child, 9)
            self.fail("the event stream child outlived the waiter")


class MigrationTests(PairTestCase):
    """A task started before the journal keeps its unread messages."""

    def legacy(self, rel, text):
        path = self.base_dir / ".pair" / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
        return path

    def test_old_inbox_held_and_thread_files_move_into_the_journal_without_labels(self):
        make_base(self.base_dir, writer="claude")
        (self.base_dir / ".pair/threads/t1").mkdir(parents=True)
        (self.base_dir / ".pair/threads/t1/meta.json").write_text(json.dumps({
            "id": "t1", "topic": "retry", "files": ["a.go"], "status": "open",
            "pair_session": "ses_test", "created_ms": 0}))
        read_before = self.legacy("inbox/writer/read/0000-reviewer.md", "Chat from reviewer: old\n")
        inbox = [self.legacy("inbox/writer/0001-reviewer.md",
                             "Chat from reviewer (user request): add a retry\n"),
                 self.legacy("inbox/writer/0002-user.md", "The user said to the reviewer: why?\n"),
                 self.legacy("inbox/reviewer/0003-writer.md", "Chat from writer: step 1 ready\n"),
                 self.legacy("threads/t1/inbox/writer/0004-reviewer.md",
                             "Chat from reviewer [t1]: AGREE: fine\n")]
        held_file = self.legacy("held/reviewer/0005-writer.md", "Chat from writer: FYI: tests pass\n")
        r = self.run_pair("init", "--base", str(self.base_dir), "--writer", "claude")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([(m["id"], m["ch"], m["from"], m["to"], m["b"])
                          for m in journal(self.base_dir)], [
            (1, "main", "reviewer", "writer", "add a retry"),
            (2, "main", "user", "writer", "The user said to the reviewer: why?"),
            (3, "main", "writer", "reviewer", "step 1 ready"),
            (4, "t1", "reviewer", "writer", "AGREE: fine")])
        self.assertEqual(held(self.base_dir, "reviewer"), ["FYI: tests pass"])
        self.assertEqual(len(unread(self.base_dir, "writer")), 2)
        for path in inbox:
            self.assertFalse(path.exists(), path)
            self.assertTrue((path.parent / "read" / path.name).exists(), path)
        self.assertTrue(read_before.exists())
        self.assertFalse(held_file.exists())
        self.run_pair("status", "--base", str(self.base_dir))
        self.assertEqual(len(journal(self.base_dir)), 4)


class LogTests(PairTestCase):
    def setUp(self):
        super().setUp()
        self.base = make_base(self.base_dir, writer="claude")
        queue_record(self.base, "writer", "reviewer", "QUESTION: retry?")
        queue_record(self.base, "writer", "reviewer", "DECISION: cache key", ch="t1")
        queue_record(self.base, "reviewer", "writer", "COUNTER: 5 times")

    def printed(self, *extra):
        r = self.run_pair("log", "--base", str(self.base), *extra)
        self.assertEqual(r.returncode, 0, r.stderr)
        return r.stdout

    def test_log_prints_every_message_rendered_oldest_first(self):
        self.assertEqual(self.printed(), "[pair#1 writer] QUESTION: retry?\n"
                                     "[pair#2 writer t1] DECISION: cache key\n"
                                     "[pair#3 reviewer] COUNTER: 5 times\n")

    def test_log_filters_by_channel_and_keeps_the_last_n(self):
        self.assertEqual(self.printed("--ch", "t1"), "[pair#2 writer t1] DECISION: cache key\n")
        self.assertEqual(self.printed("--ch", "main", "--last", "1"), "[pair#3 reviewer] COUNTER: 5 times\n")
        self.assertEqual(self.printed("--last", "2"), "[pair#2 writer t1] DECISION: cache key\n"
                                                  "[pair#3 reviewer] COUNTER: 5 times\n")


OPENCODE_V2 = HERE / "testdata" / "opencode-v2"
TURN_END_EVENTS = {
    "turn-succeeded-subagent.sse": "session.execution.succeeded",
    "turn-failed-quota.sse": "session.execution.failed",
    "turn-interrupted.sse": "session.execution.interrupted",
}


def sse_events(path):
    events = []
    for block in path.read_text(encoding="utf-8").split("\n\n"):
        if block.startswith("data: "):
            events.append(json.loads(block[len("data: "):]))
    return events


class OpenCodeV2Fixtures(unittest.TestCase):
    def test_no_recorded_fixture_holds_a_local_path_or_a_private_name(self):
        """The repository is public: the recorded OpenCode fixtures of the task and the
        autopilot skills hold no home, temp or scratch path and no private name, as raw text
        or base64. The private names come from .workspace/private-names.txt above the clone,
        when it exists; a hit names the file only."""
        import base64
        roots = [OPENCODE_V2, HERE.parents[1] / "autopilot/service/tests/testdata/opencode-v2"]
        patterns = [re.compile(rb"/Users/|/home/[a-z]|/private/(tmp|var)|/var/folders")]
        for folder in HERE.parents:
            names = folder / ".workspace" / "private-names.txt"
            if names.is_file():
                patterns += [re.compile(re.escape(n.strip().encode()), re.I)
                             for n in names.read_text(encoding="utf-8").splitlines() if n.strip()]
                break
        encoded = re.compile(rb"[A-Za-z0-9+/]{16,}={0,2}")
        files = [f for root in roots for f in sorted(root.rglob("*")) if f.is_file()]
        self.assertGreater(len(files), 10)
        for path in files:
            data = path.read_bytes()
            texts = [data]
            for match in encoded.finditer(data):
                raw = match.group(0)
                with contextlib.suppress(ValueError):
                    texts.append(base64.b64decode(raw + b"=" * (-len(raw) % 4)))
            hit = any(p.search(t) for p in patterns for t in texts)
            self.assertFalse(hit, f"{path.relative_to(HERE.parents[2])} holds a local path or a private name")

    def test_every_json_fixture_parses(self):
        files = sorted(OPENCODE_V2.glob("*/*.json"))
        self.assertGreater(len(files), 0)
        for path in files:
            with self.subTest(path.name):
                self.assertTrue(json.loads(path.read_text(encoding="utf-8")))

    def test_every_stream_block_is_a_typed_event_or_a_comment(self):
        for path in sorted(OPENCODE_V2.glob("events/*.sse")):
            with self.subTest(path.name):
                blocks = [b for b in path.read_text(encoding="utf-8").split("\n\n") if b]
                self.assertTrue(all(b.startswith(("data: ", ": ")) for b in blocks))
                self.assertTrue(all(e["id"] and e["type"] for e in sse_events(path)))

    def test_each_recorded_turn_ends_with_its_execution_event(self):
        for name, end in TURN_END_EVENTS.items():
            with self.subTest(name):
                types = [e["type"] for e in sse_events(OPENCODE_V2 / "events" / name)]
                execution = [t for t in types if t.startswith("session.execution.")]
                self.assertEqual(execution[0], "session.execution.started")
                self.assertEqual(execution[-1], end)
                self.assertNotIn("session.idle", types)

    def test_the_contract_names_only_tools_the_recorded_registry_has(self):
        contract = (HERE.parents[2] / "harness" / "opencode" / "opencode.md").read_text(encoding="utf-8")
        flagged = {"cancel", "todowrite"}
        # The registry sentence: from "Its tool registry" to the first blank line.
        registry = re.search(r"Its tool registry.*?\n\n", contract, re.S).group(0)
        listed = set(re.findall(r"`([a-z_]+)`", registry.split("`cancel` and")[0].split("is:", 1)[1]))
        # Tool calls written as `name({ ... })` anywhere in the contract.
        called = set(re.findall(r"`([a-z_]+)\(\{", contract))
        readme = (OPENCODE_V2 / "README.md").read_text(encoding="utf-8")
        seen = re.search(r"Tools the model saw.*?\n\n", readme, re.S).group(0)
        recorded = set(re.findall(r"\b([a-z]+)\b", seen.split("`task-planner`:", 1)[1].split(". `explore`", 1)[0]))
        self.assertIn("subagent", recorded)
        export = json.loads((OPENCODE_V2 / "export" / "subagent-parent.json").read_text(encoding="utf-8"))
        exported = {i["name"] for m in export["messages"] for i in m.get("content", []) if i.get("type") == "tool"}
        self.assertTrue(exported <= recorded, exported - recorded)
        self.assertEqual(sorted(listed - recorded), [])
        self.assertEqual(sorted(called - recorded - flagged), [])
        for name in flagged:
            with self.subTest(name):
                self.assertNotIn(name, recorded)
                paragraphs = [p for p in contract.split("\n\n") if f"`{name}`" in p]
                self.assertTrue(paragraphs)
                self.assertTrue(all("flag" in p for p in paragraphs), paragraphs)

    def test_every_backticked_word_in_the_contract_is_a_recorded_tool_or_a_known_non_tool(self):
        contract = (HERE.parents[2] / "harness" / "opencode" / "opencode.md").read_text(encoding="utf-8")
        readme = (OPENCODE_V2 / "README.md").read_text(encoding="utf-8")
        seen = re.search(r"Tools the model saw.*?\n\n", readme, re.S).group(0)
        recorded = set(re.findall(r"\b([a-z]+)\b", seen.split("`task-planner`:", 1)[1].split(". `explore`", 1)[0]))
        flagged = {"cancel", "todowrite"}
        # Backticked words that name an agent, a parameter, a flag, an event state or a value, not a tool.
        non_tools = {
            "sessionID", "planning", "main", "runner", "general", "medium", "high", "full_codemode", "todo",
            "timeout", "model", "agent", "instructions", "permission", "interrupted", "failed",
            "quality", "security", "testing", "documentation", "implementation", "simplification",
            "browser_tabs", "browser_navigate", "sleep",
        }
        v1_tools = {"bash", "task", "task_id", "list", "todoread", "background_shell",
                    "background_shell_stop"}
        patch_model_families = {"patch"}
        non_patch_model_families = {"edit", "write"}
        words = set(re.findall(r"`([a-z_]+)`", contract))
        self.assertEqual(sorted(words & v1_tools), [])
        self.assertTrue(patch_model_families | non_patch_model_families >= {"patch", "edit", "write"})
        self.assertEqual(sorted(words - recorded - flagged - patch_model_families - non_tools), [])

    def test_the_subagent_export_holds_the_call_the_follow_up_and_the_notices(self):
        export = json.loads((OPENCODE_V2 / "export" / "subagent-parent.json").read_text(encoding="utf-8"))
        calls = [item for m in export["messages"] for item in m.get("content", [])
                 if item.get("type") == "tool" and item["name"] == "subagent"]
        notices = [m["text"] for m in export["messages"] if m["type"] == "synthetic"]
        self.assertEqual(len(calls), 2)
        self.assertNotIn("sessionID", calls[0]["state"]["input"])
        self.assertEqual(calls[1]["state"]["input"]["sessionID"], calls[0]["state"]["metadata"]["sessionID"])
        self.assertEqual(len(notices), 2)
        self.assertTrue(all(n.startswith('<background-result kind="subagent"') for n in notices))


class DiscussOpenCodeTests(unittest.TestCase):
    """`task discuss` reads the main OpenCode 2 conversation from `opencode session export`."""

    def setUp(self):
        sys.path.insert(0, str(HERE))
        import discuss
        self.discuss = discuss
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)

    def fake_opencode(self, script):
        tool = self.root / "opencode"
        tool.write_text("#!/bin/sh\n" + script)
        tool.chmod(tool.stat().st_mode | stat.S_IEXEC)
        path = f"{self.root}{os.pathsep}{os.environ['PATH']}"
        patcher = unittest.mock.patch.dict(os.environ, {"PATH": path})
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_an_export_turns_into_the_user_and_assistant_texts(self):
        export = OPENCODE_V2 / "export" / "subagent-parent.json"
        self.fake_opencode(f'echo "$*" > {self.root}/argv\ncat {export}\n')
        chat = self.discuss.opencode_messages("ses_parent")
        self.assertEqual((self.root / "argv").read_text().strip(), "session export ses_parent")
        self.assertEqual([role for role, _text in chat],
                         ["user", "assistant", "assistant", "user", "assistant", "assistant"])
        self.assertTrue(chat[0][1].startswith("Call the subagent tool once: agent explore"))
        self.assertTrue(chat[1][1].endswith("Launched the `explore` subagent in the background."))
        self.assertEqual((chat[2][1], chat[5][1]), ("done", "done"))
        # subagent notices, idle markers, reasoning and tool calls are not chat
        self.assertFalse(any("background-result" in text for _role, text in chat))

    def test_a_failed_export_names_the_command_and_its_error(self):
        self.fake_opencode("echo 'Session not found: ses_gone' >&2\nexit 1\n")
        with self.assertRaises(self.discuss.DiscussError) as caught:
            self.discuss.opencode_messages("ses_gone")
        self.assertEqual(str(caught.exception),
                         "opencode session export ses_gone: Session not found: ses_gone")


ENSURE_AGY = HERE.parents[1] / "antigravity" / "scripts" / "ensure-agy.sh"
AGY_SEP = "--- STANDING INSTRUCTIONS FROM THE LAUNCHER, NOT TYPED BY THE USER ---"
FAKE_AGY = """#!/bin/sh
if [ "$1" = login ]; then exit "${FAKE_AGY_LOGIN:-0}"; fi
exec python3 -c 'import json, os, sys
keys = ("PAIR_BASE", "PAIR_ROLE", "AGY_SESSION_FILE")
with open(os.environ["FAKE_AGY_LOG"], "w") as out:
    json.dump({"argv": sys.argv[1:], "env": {k: os.environ.get(k) for k in keys}}, out)' "$@"
"""


class AntigravityPairTests(PairTestCase):
    """agy (Antigravity) as a pair role or a single session: init, the start line, resume."""

    def cfg(self, base=None):
        return json.loads(((base or self.base_dir) / ".pair/config.json").read_text())

    def write_cfg(self, cfg, base=None):
        ((base or self.base_dir) / ".pair/config.json").write_text(json.dumps(cfg))

    def init(self, *extra, base=None):
        return self.run_pair("init", "--base", str(base or self.base_dir), *extra)

    def agy_command(self, *extra, base=None):
        return self.run_pair("agy-command", "--base", str(base or self.base_dir), *extra)

    def fake_agy(self, login=0):
        """A stand-in agy: `login --status` exits `login`; a start records argv and env."""
        tool = self.root / "agy"
        tool.write_text(FAKE_AGY)
        tool.chmod(tool.stat().st_mode | stat.S_IEXEC)
        log = self.root / "agy-start.json"
        return {"AGY": str(tool), "AGY_SKIP_UPDATE": "1", "FAKE_AGY_LOG": str(log),
                "FAKE_AGY_LOGIN": str(login)}, log

    def run_line(self, argv, env):
        full = dict(os.environ)
        for name in (*HARNESS_ENV, "PAIR_BASE", "PAIR_ROLE"):
            full.pop(name, None)
        full.update(env)
        return subprocess.run(argv, capture_output=True, text=True, env=full, timeout=60)

    def split_tree(self, reviewer_argv):
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True, "splitForegroundShell": "zsh",
            "splitForeground": reviewer_argv}]}]}}}))

    def test_init_takes_an_antigravity_writer_or_reviewer(self):
        self.signed_in()  # an opencode that logs every call: no pair below may reach it
        cases = ((("--writer", "antigravity"), "antigravity", "claude"),
                 (("--writer", "claude", "--reviewer", "antigravity"), "claude", "antigravity"),
                 (("--writer", "antigravity", "--reviewer", "opencode"), "antigravity", "opencode"))
        for n, (argv, writer, reviewer) in enumerate(cases):
            with self.subTest(argv=argv):
                base = self.root / f"case{n}"
                base.mkdir()
                r = self.init(*argv, base=base)
                self.assertEqual(r.returncode, 0, r.stderr)
                roles = self.cfg(base)["roles"]
                self.assertEqual((roles["writer"]["kind"], roles["reviewer"]["kind"]),
                                 (writer, reviewer))
                for role, kind in roles.items():
                    self.assertEqual((base / f".pair/claude-{role}-settings.json").exists(),
                                     kind["kind"] == "claude")
                has_opencode = "opencode" in (writer, reviewer)
                self.assertEqual((base / ".opencode/opencode.json").exists(), has_opencode)
                self.assertEqual("opencode_provider" in self.cfg(base), has_opencode)
        self.assertFalse((self.root / "auth.log").exists())

    def test_only_claude_runs_twice_in_a_pair(self):
        for kind in ("opencode", "antigravity"):
            with self.subTest(kind=kind):
                r = self.init("--writer", kind, "--reviewer", kind)
                self.assertEqual(r.returncode, 1)
                self.assertIn(f"another agent kind than the {kind} writer", r.stderr)
                self.assertFalse((self.base_dir / ".pair").exists())
        r = self.init("--writer", "claude", "--reviewer", "claude")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.cfg()["roles"], {"writer": {"kind": "claude"},
                                               "reviewer": {"kind": "claude"}})

    def test_the_claude_provider_gives_every_writer_a_claude_reviewer(self):
        self.signed_in()  # no OpenCode role: no sign-in check may run
        for n, writer in enumerate(("claude", "opencode", "antigravity")):
            with self.subTest(writer=writer):
                base = self.root / f"claude{n}"
                base.mkdir()
                if writer == "opencode":
                    self.serve_opencode()
                r = self.init("--writer", writer, "--provider", "claude", base=base)
                self.assertEqual(r.returncode, 0, r.stderr)
                cfg = self.cfg(base)
                self.assertEqual(cfg["roles"]["reviewer"], {"kind": "claude"})
                for role in ("writer", "reviewer"):
                    self.assertEqual(
                        (base / f".pair/claude-{role}-settings.json").exists(),
                        cfg["roles"][role]["kind"] == "claude")
                self.assertEqual("opencode_provider" in cfg, writer == "opencode")

    def test_the_claude_provider_refuses_another_reviewer_and_an_opencode_writer_session(self):
        r = self.init("--writer", "claude", "--reviewer", "opencode", "--provider", "claude")
        self.assertEqual(r.returncode, 1)
        self.assertIn("leave out --reviewer opencode", r.stderr)
        self.assertFalse((self.base_dir / ".pair").exists())
        r = self.run_pair("opencode-args", "--base", str(self.base_dir), "--provider", "claude")
        self.assertEqual(r.returncode, 1)
        self.assertIn("sets no OpenCode provider", r.stderr)
        self.assertFalse((self.base_dir / ".task-stage").exists())
        self.assertEqual(self.init("--writer", "claude", "--reviewer", "antigravity").returncode, 0)
        r = self.init("--writer", "claude", "--provider", "claude")
        self.assertEqual(r.returncode, 1)
        self.assertIn("started with the antigravity reviewer", r.stderr)

    def test_a_claude_reviewer_of_a_claude_writer_starts_on_opus_high_in_every_stage(self):
        self.assertEqual(self.init("--writer", "claude", "--provider", "claude").returncode, 0)
        self.split_tree(["claude"])
        base = self.base_dir.resolve()
        for stage in ("plan", "impl"):
            with self.subTest(stage=stage):
                cfg = self.cfg()
                cfg["stage"] = stage
                (base / ".pair/config.json").write_text(json.dumps(cfg))
                r = self.run_pair("launch", "--base", str(base), "--session", "SID-1")
                self.assertEqual(r.returncode, 0, r.stderr)
                start = (base / ".pair/reviewer-start.sh").read_text()
                self.assertIn("--model claude-opus-5-5 --effort high ", start)
                self.assertIn(f"--settings {base}/.pair/claude-reviewer-settings.json ", start)
                self.assertIn("--disallowedTools Edit Write NotebookEdit", start)

    def test_a_reinit_keeps_the_reviewer_and_refuses_another(self):
        self.assertEqual(self.init("--writer", "claude", "--reviewer", "antigravity").returncode, 0)
        self.assertEqual(self.init("--writer", "claude").returncode, 0)
        self.assertEqual(self.cfg()["roles"]["reviewer"]["kind"], "antigravity")
        r = self.init("--writer", "claude", "--reviewer", "opencode")
        self.assertEqual(r.returncode, 1)
        self.assertIn("started with the antigravity reviewer", r.stderr)

    def test_google_runs_the_opencode_role_on_antigravity(self):
        self.signed_in()  # no Google sign-in in OpenCode: google never needs one
        r = self.init("--writer", "claude", "--provider", "google")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.cfg()["roles"], {"writer": {"kind": "claude"},
                                               "reviewer": {"kind": "antigravity"}})
        self.assertFalse((self.base_dir / ".opencode").exists())
        self.assertFalse((self.root / "auth.log").exists())
        # an Antigravity writer already has no OpenCode role: google keeps the Claude reviewer
        other_base = self.root / "agy-writer"
        other_base.mkdir()
        self.assertEqual(self.init("--writer", "antigravity", "--provider", "google",
                                   base=other_base).returncode, 0)
        self.assertEqual(self.cfg(other_base)["roles"]["reviewer"]["kind"], "claude")

    def test_google_never_starts_opencode_and_names_the_escape(self):
        refused = (("init", "--base", str(self.base_dir), "--writer", "opencode"),
                   ("init", "--base", str(self.base_dir), "--writer", "claude",
                    "--reviewer", "opencode"),
                   ("opencode-args", "--base", str(self.base_dir)))
        for argv in refused:
            with self.subTest(argv=argv):
                r = self.run_pair(*argv, "--provider", "google")
                self.assertEqual(r.returncode, 1)
                self.assertIn("runs on Antigravity", r.stderr)
                self.assertIn("--provider google-opencode", r.stderr)
        self.assertFalse((self.base_dir / ".pair").exists())
        self.assertFalse((self.base_dir / ".task-stage").exists())
        base = make_base(self.base_dir, writer="claude")
        r = self.run_pair("launch", "--base", str(base), "--session", "SID-1",
                          "--provider", "google")
        self.assertEqual(r.returncode, 1)
        self.assertIn("google-opencode", r.stderr)
        self.assertEqual(self.agterm_calls(), [])

    def test_google_opencode_keeps_the_reviewer_in_opencode_on_google(self):
        self.signed_in("google-ai-plan")
        self.serve_opencode()
        r = self.init("--writer", "claude", "--provider", "google-opencode")
        self.assertEqual(r.returncode, 0, r.stderr)
        cfg = self.cfg()
        self.assertEqual((cfg["roles"]["reviewer"]["kind"], cfg["opencode_provider"]),
                         ("opencode", "google"))

    def test_the_agy_reviewer_start_line(self):
        self.init("--writer", "claude", "--reviewer", "antigravity")
        self.split_tree(["/opt/agy/bin/agy", "--model", "gemini-4-carbon-high"])
        r = self.run_pair("launch", "--base", str(self.base_dir), "--session", "SID-1")
        self.assertEqual(r.returncode, 0, r.stderr)
        base = self.base_dir.resolve()
        script = base / ".pair/reviewer-start.sh"
        brief_file = base / ".pair/reviewer-brief.txt"
        self.assertEqual(script.read_text(), (
            f"#!/bin/sh\nAGY=$(sh \"{ENSURE_AGY}\" --require-login) && exec env "
            f"PAIR_BASE=\"{base}\" PAIR_ROLE=reviewer "
            f"AGY_SESSION_FILE=\"{base}/.pair/agy-reviewer.session\" \"$AGY\" "
            f"--settings \"{base}/.pair/agy-reviewer.settings.json\" "
            "--model gemini-4-carbon-high --dangerously-skip-permissions "
            f"--log-file \"{base}/.pair/agy-reviewer.log\" "
            f"-i \"Pair mode start: follow the pair brief below now. {AGY_SEP} "
            f"$(cat {brief_file})\"\n"))
        self.assertTrue(ENSURE_AGY.is_file())
        brief = brief_file.read_text()
        self.assertIn("READ-ONLY", brief)
        self.assertIn(f"wait --base {base} --role reviewer with run_command and "
                      "WaitMsBeforeAsync 500", brief)
        self.assertEqual(self.cfg()["opencode"], {"session": None})

    def test_the_start_line_runs_ensure_agy_then_agy_with_the_pair_env_and_the_brief(self):
        self.init("--writer", "claude", "--reviewer", "antigravity")
        self.split_tree(["agy"])
        self.assertEqual(self.run_pair("launch", "--base", str(self.base_dir),
                                       "--session", "SID-1").returncode, 0)
        base = self.base_dir.resolve()
        env, log = self.fake_agy()
        r = self.run_line(["sh", str(base / ".pair/reviewer-start.sh")], env)
        self.assertEqual(r.returncode, 0, r.stderr)
        started = json.loads(log.read_text())
        brief = (base / ".pair/reviewer-brief.txt").read_text()
        self.assertEqual(started["argv"], [
            "--settings", f"{base}/.pair/agy-reviewer.settings.json",
            "--model", "gemini-4-carbon-high", "--dangerously-skip-permissions",
            "--log-file", f"{base}/.pair/agy-reviewer.log",
            "-i", f"Pair mode start: follow the pair brief below now. {AGY_SEP} {brief}"])
        self.assertEqual(started["env"], {"PAIR_BASE": str(base), "PAIR_ROLE": "reviewer",
                                          "AGY_SESSION_FILE": f"{base}/.pair/agy-reviewer.session"})
        # not signed in: ensure-agy exits 3 and agy never starts
        log.unlink()
        env, log = self.fake_agy(login=1)
        r = self.run_line(["sh", str(base / ".pair/reviewer-start.sh")], env)
        self.assertEqual(r.returncode, 3)
        self.assertIn("agy login", r.stderr)
        self.assertFalse(log.exists())

    def test_each_stage_runs_its_model_and_resumes_the_recorded_conversation(self):
        self.init("--writer", "claude", "--reviewer", "antigravity")
        session_file = self.base_dir / ".pair/agy-reviewer.session"
        session_file.write_text("conv-1\n")
        r = self.agy_command("--role", "reviewer")
        self.assertEqual(r.returncode, 0, r.stderr)
        # agy no longer has the conversation: a new one starts
        self.assertIn(" --model gemini-4-carbon-high --dangerously-skip-permissions -i ",
                      r.stdout)
        (self.root / "agy/conversations").mkdir(parents=True)
        (self.root / "agy/conversations/conv-1.db").write_text("")
        cfg = self.cfg()
        cfg["stage"] = "impl"
        self.write_cfg(cfg)
        r = self.agy_command("--role", "reviewer")
        self.assertIn(" --model gemini-4-neon-high --dangerously-skip-permissions "
                      "--conversation conv-1 -i ", r.stdout)
        # the id is never assigned up front: the file stays what the agy hook wrote
        self.assertEqual(session_file.read_text(), "conv-1\n")

    def test_fresh_drops_the_conversation_and_finish_keeps_the_reviewers(self):
        self.init("--writer", "antigravity")
        (self.root / "agy/brain/conv-w").mkdir(parents=True)
        (self.root / "agy/brain/conv-r").mkdir(parents=True)
        writer_file = self.base_dir / ".pair/agy-writer.session"
        cfg = self.cfg()
        cfg["fresh"] = "finish"
        self.write_cfg(cfg)
        writer_file.write_text("conv-w\n")
        r = self.agy_command()
        self.assertNotIn("--conversation", r.stdout)
        self.assertFalse(writer_file.exists())
        # the reviewer of a pair keeps its conversation through fresh --then finish
        reviewer_file = self.base_dir / ".pair/agy-reviewer.session"
        cfg = self.cfg()
        cfg["roles"] = {"writer": {"kind": "claude"}, "reviewer": {"kind": "antigravity"}}
        self.write_cfg(cfg)
        reviewer_file.write_text("conv-r\n")
        self.assertIn("--conversation conv-r", self.agy_command("--role", "reviewer").stdout)
        cfg["fresh"] = "impl"
        self.write_cfg(cfg)
        self.assertNotIn("--conversation", self.agy_command("--role", "reviewer").stdout)
        self.assertFalse(reviewer_file.exists())

    def test_the_writer_line_of_a_pair_and_of_a_single_session(self):
        self.init("--writer", "antigravity")
        base = self.base_dir.resolve()
        r = self.agy_command("--prompt", "task plan", "--system", "Standing rules.",
                             "--launcher", "/x/new-task.sh", "--branch", "abc-1")
        self.assertEqual(r.returncode, 0, r.stderr)
        line = r.stdout.strip()
        self.assertEqual(line, (
            f"AGY=$(sh \"{ENSURE_AGY}\" --require-login) && env PAIR_BASE=\"{base}\" "
            f"PAIR_ROLE=writer AGY_SESSION_FILE=\"{base}/.pair/agy-writer.session\" \"$AGY\" "
            f"--settings \"{base}/.pair/agy-writer.settings.json\" --model gemini-4-carbon-high --dangerously-skip-permissions "
            f"-i \"task plan {AGY_SEP} Standing rules.\""))
        self.assertEqual(self.cfg()["launcher"], {"script": "/x/new-task.sh", "branch": "abc-1"})
        self.assertNotIn("harness", self.cfg())
        env, log = self.fake_agy()
        self.assertEqual(self.run_line(["sh", "-c", line], env).returncode, 0)
        self.assertEqual(json.loads(log.read_text())["env"]["PAIR_ROLE"], "writer")
        single = self.root / "single"
        single.mkdir()
        r = self.agy_command("--system", "Standing rules.", base=single)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads((single / ".task-stage").read_text())["harness"],
                         "antigravity")
        log.unlink()
        self.assertEqual(self.run_line(["sh", "-c", r.stdout.strip()], env).returncode, 0)
        started = json.loads(log.read_text())
        self.assertEqual(started["env"], {"PAIR_BASE": None, "PAIR_ROLE": None,
                                          "AGY_SESSION_FILE": f"{single.resolve()}/.task-agy.session"})
        self.assertEqual(started["argv"][-1], "Session start: read the standing instructions "
                                              f"below, then wait for the user. {AGY_SEP} "
                                              "Standing rules.")

    def test_a_single_agy_session_turned_into_a_pair_writer_keeps_its_conversation(self):
        (self.base_dir / ".task-agy.session").write_text("conv-9\n")
        (self.root / "agy/brain/conv-9").mkdir(parents=True)
        self.init("--writer", "antigravity")
        r = self.agy_command()
        self.assertIn("--conversation conv-9", r.stdout)
        self.assertIn(".pair/agy-writer.session", r.stdout)

    def test_the_running_agy_records_its_own_conversation(self):
        self.init("--writer", "antigravity")
        r = self.agy_command("--resume-id", "conv-2")
        self.assertEqual(r.returncode, 0, r.stderr)
        writer_file = self.base_dir / ".pair/agy-writer.session"
        self.assertEqual(writer_file.read_text(), "conv-2\n")
        cfg = self.cfg()
        cfg["stage"] = "impl"
        self.write_cfg(cfg)
        # an agy started from a Claude Code shell inherits CLAUDE_CODE_SESSION_ID
        self.env.update({"ANTIGRAVITY_CONVERSATION_ID": "conv-3",
                         "CLAUDE_CODE_SESSION_ID": "11111111-2222-3333-4444-555555555555"})
        r = self.run_pair("stage", "impl", "--base", str(self.base_dir))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(writer_file.read_text(), "conv-3\n")
        self.assertNotIn("claude_session", self.cfg())

    def test_agy_trusts_the_base_by_its_logical_and_physical_path(self):
        # agy shows a trust question in a folder missing from trustedWorkspaces, and the -i
        # prompt waits behind it; it matches the exact logical $PWD
        physical = self.base_dir.resolve()
        logical = self.root / "logical-link"
        logical.symlink_to(physical)
        self.init("--writer", "antigravity")
        r = self.agy_command("--prompt", "task plan", base=logical)
        self.assertEqual(r.returncode, 0, r.stderr)
        settings = physical / ".pair/agy-writer.settings.json"
        self.assertIn(f"--settings \"{settings}\" ", r.stdout)
        trusted = json.loads(settings.read_text())["trustedWorkspaces"]
        self.assertEqual(trusted[0], os.path.realpath(physical))
        self.assertIn(str(logical), trusted)
        # a restart from a shell that has only the physical path keeps the logical one
        self.agy_command(base=physical)
        self.assertEqual(json.loads(settings.read_text())["trustedWorkspaces"], trusted)
        # a single session gets its own file, with the caller's logical $PWD
        single = self.root / "single"
        single.mkdir()
        self.env["PWD"] = str(self.root / "single-link")
        (self.root / "single-link").symlink_to(single)
        r = self.agy_command(base=single)
        single_settings = single.resolve() / ".task-agy.settings.json"
        self.assertIn(f"--settings \"{single_settings}\" ", r.stdout)
        trusted = json.loads(single_settings.read_text())["trustedWorkspaces"]
        self.assertEqual(trusted[0], os.path.realpath(single))
        self.assertIn(str(self.root / "single-link"), trusted)
        self.assertTrue(all(os.path.realpath(p) == trusted[0] for p in trusted))
        # the start line hands the file to agy
        env, log = self.fake_agy()
        self.assertEqual(self.run_line(["sh", "-c", r.stdout.strip()], env).returncode, 0)
        argv = json.loads(log.read_text())["argv"]
        self.assertEqual(argv[argv.index("--settings") + 1], str(single_settings))

    def test_shell_special_text_is_refused(self):
        for bad in ('say "hi"', "cost $5", "it's"):
            with self.subTest(bad=bad):
                r = self.agy_command("--prompt", bad)
                self.assertEqual(r.returncode, 1)
                self.assertIn("shell-special", r.stderr)

    def test_inspect_and_paired_see_an_agy_pane(self):
        self.init("--writer", "claude", "--reviewer", "antigravity")
        self.tree.write_text(json.dumps({"result": {"tree": {"workspaces": [{"sessions": [{
            "id": "SID-1", "hasSplit": True,
            # an agy may run a claude-* model: it is still agy
            "foreground": ["/opt/agy/bin/agy", "--model", "claude-opus-5-5-high"],
            "splitForeground": ["agy", "--log-file", "x"]}]}]}}}))
        r = self.run_pair("inspect", "--session", "SID-1", "--get", "writer")
        self.assertEqual(r.stdout.strip(), "antigravity")
        r = self.run_pair("inspect", "--base", str(self.base_dir), "--session", "SID-1",
                          "--get", "paired")
        self.assertEqual(r.stdout.strip(), "1")

    def test_only_the_agy_reviewer_process_counts_as_the_reviewer(self):
        sys.path.insert(0, str(HERE))
        import pair
        self.init("--writer", "claude", "--reviewer", "antigravity")
        base = self.base_dir.resolve()
        cfg = self.cfg()
        log = base / ".pair/agy-reviewer.log"
        self.assertTrue(pair.is_reviewer_process(
            base, cfg, f"/opt/agy/bin/agy --model m --log-file {log} -i brief"))
        self.assertFalse(pair.is_reviewer_process(
            base, cfg, f"/opt/agy/bin/agy --model m --log-file {log}.old -i brief"))
        self.assertFalse(pair.is_reviewer_process(base, cfg, f"tail -f {log}"))


class AntigravityHookTests(PairTestCase):
    """The pair hooks take an agy role as a Claude one: harness/antigravity/hook.py sends
    them Claude-shaped payloads (session_id, prompt, hook_event_name, tool_name,
    tool_input.file_path, stop_hook_active)."""

    def hook(self, command, base, role, **payload):
        return self.run_pair(command, "--base", str(base), "--role", role,
                             stdin=json.dumps(payload))

    def test_user_prompt_forwards_only_what_the_user_typed(self):
        base = make_base(self.base_dir, writer="claude", reviewer="antigravity")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.hook("user-prompt", base, "reviewer", hook_event_name="UserPromptSubmit",
                      prompt=f"is this right? {AGY_SEP} the long pair brief")
        self.assertEqual(r.returncode, 0, r.stderr)
        [msg] = unread(base, "writer")
        self.assertTrue(msg["b"].endswith(": is this right?"))
        # the first prompt of a fresh agy launch comes from the launcher, never the user
        fresh = "Pair mode start: your context was cleared on purpose. Follow the pair brief"
        r = self.hook("user-prompt", base, "reviewer", hook_event_name="UserPromptSubmit",
                      prompt=f"Implementation: your context was cleared on purpose. {AGY_SEP} "
                             f"{fresh}")
        self.assertEqual(len(unread(base, "writer")), 1)
        self.assertIn("TASK STAGE: IMPL", r.stdout)

    def test_an_agy_writer_gets_the_reminder_and_the_agy_rearm(self):
        base = make_base(self.base_dir, writer="antigravity")
        r = self.hook("user-prompt", base, "writer", hook_event_name="UserPromptSubmit",
                      prompt="fix the bug")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("PAIR MODE: pair.py does not forward", r.stdout)
        self.assertIn("PAIR WAITER DOWN", r.stdout)
        self.assertIn("with run_command and WaitMsBeforeAsync 500", r.stdout)
        self.assertNotIn("run_in_background", r.stdout)
        self.assertEqual(unread(base, "reviewer"), [])

    def test_guard_hands_over_the_backlog_and_blocks_a_stop(self):
        base = make_base(self.base_dir, writer="antigravity")
        self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="first")
        r = self.hook("guard", base, "writer", hook_event_name="PostToolUse",
                      tool_name="view_file")
        text = json.loads(r.stdout)["hookSpecificOutput"]["additionalContext"]
        self.assertIn("[pair#1 reviewer] first", text)
        self.assertIn(f"wait --base {base.resolve()} --role writer with run_command", text)
        r = self.hook("guard", base, "writer", hook_event_name="Stop")
        self.assertEqual(json.loads(r.stdout)["decision"], "block")
        r = self.hook("guard", base, "writer", hook_event_name="Stop", stop_hook_active=True)
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_the_run_command_call_that_starts_the_wait_is_not_nagged(self):
        base = make_base(self.base_dir, writer="antigravity")
        self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin", stdin="first")
        r = self.hook("guard", base, "writer", hook_event_name="PostToolUse",
                      tool_name="run_command", tool_input={
                          "CommandLine": f"python3 {PAIR} wait --base {base} --role writer"})
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        self.assertEqual(len(unread(base, "writer")), 1)

    def test_a_stop_reads_the_agy_transcript_for_an_ask_user_call(self):
        base = make_base(self.base_dir, writer="antigravity")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")

        def transcript(*steps):
            path = self.root / "transcript_full.jsonl"
            path.write_text("".join(json.dumps(s) + "\n" for s in steps))
            return str(path)
        user = {"type": "USER_INPUT", "content": "<USER_REQUEST>\nfix it\n</USER_REQUEST>"}
        asked = transcript(user, {"type": "PLANNER_RESPONSE", "content": None,
                                  "tool_calls": [{"name": "ask_question", "args": {}}]},
                           {"type": "PLANNER_RESPONSE", "content": "Shall I also deploy?"})
        r = self.hook("guard", base, "writer", hook_event_name="Stop", transcript_path=asked)
        self.assertEqual((r.returncode, r.stdout), (0, ""))
        chat = transcript(user, {"type": "PLANNER_RESPONSE", "content": "Shall I also deploy?"})
        r = self.hook("guard", base, "writer", hook_event_name="Stop", transcript_path=chat)
        self.assertIn("PAIR STOP CHECK", json.loads(r.stdout)["reason"])

    def test_a_native_agy_edit_lands_and_an_open_thread_denies_it(self):
        base = make_base(self.base_dir, writer="antigravity")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        r = self.hook("guard", base, "writer", hook_event_name="PostToolUse",
                      tool_name="write_to_file", tool_input={"file_path": str(base / "svc/a.go")})
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(held(base, "reviewer"), ["LANDED: svc/a.go"])
        thread = base / ".pair/threads/t1"
        thread.mkdir(parents=True)
        (thread / "meta.json").write_text(json.dumps(
            {"id": "t1", "topic": "t", "files": ["svc/a.go"], "status": "open", "created_ms": 0}))
        r = self.hook("edit-guard", base, "writer", tool_name="replace_file_content",
                      cwd=str(base), tool_input={"file_path": "svc/a.go"})
        self.assertEqual(json.loads(r.stdout)["hookSpecificOutput"]["permissionDecision"], "deny")

    def test_session_start_rearms_and_records_the_conversation(self):
        base = make_base(self.base_dir, writer="antigravity")
        r = self.hook("session-start", base, "writer", hook_event_name="SessionStart",
                      session_id="conv-5")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn(f"wait --base {base.resolve()} --role writer now with run_command",
                      r.stdout)
        self.assertEqual((base / ".pair/agy-writer.session").read_text(), "conv-5\n")
        self.assertNotIn("claude_session", json.loads((base / ".pair/config.json").read_text()))

    def test_status_and_delivery_go_through_the_waiter(self):
        base = make_base(self.base_dir, writer="antigravity")
        (base / ".pair" / "waiter-writer.pid").write_text(f"{os.getpid()}\n")
        status = json.loads(self.run_pair("status", "--base", str(base)).stdout)
        self.assertEqual(status["roles"]["writer"], {"kind": "antigravity", "pane": "left",
                                                     "reachable": True, "unread": 0})
        r = self.run_pair("send", "--base", str(base), "--to", "writer", "--stdin",
                          stdin="QUESTION: why?")
        self.assertEqual(json.loads(r.stdout), {"sent": 1, "delivered": True})
        r = self.run_pair("flush", "--base", str(base), "--to", "writer")
        self.assertEqual(r.returncode, 1)
        self.assertIn("the writer runs in Antigravity; its next wait", r.stderr)


class DiscussAntigravityTests(unittest.TestCase):
    """`task discuss` from an agy session: its transcript, an agy popup and wrap-up."""

    def setUp(self):
        sys.path.insert(0, str(HERE))
        import discuss
        self.discuss = discuss
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        patcher = unittest.mock.patch.dict(os.environ, {"AGY_DATA_DIR": str(self.root / "agy")})
        patcher.start()
        self.addCleanup(patcher.stop)

    def transcript(self, conversation, *steps):
        path = (self.root / "agy/brain" / conversation / ".system_generated/logs"
                / "transcript_full.jsonl")
        path.parent.mkdir(parents=True)
        path.write_text("".join(json.dumps(s) + "\n" for s in steps))
        return path

    def test_the_transcript_turns_into_the_user_and_assistant_texts(self):
        path = self.transcript(
            "conv-1",
            {"type": "USER_INPUT", "content": "<USER_REQUEST>\nwhy this?\n</USER_REQUEST>\n"
                                              "<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA>"},
            {"type": "SYSTEM_MESSAGE", "content": "system"},
            {"type": "PLANNER_RESPONSE", "content": None, "tool_calls": [{"name": "x"}]},
            {"type": "PLANNER_RESPONSE", "content": "Because of A."})
        self.assertEqual(self.discuss.agy_transcript("conv-1"), str(path))
        self.assertEqual(self.discuss.agy_messages(str(path)),
                         [("user", "why this?"), ("assistant", "Because of A.")])

    def test_agy_is_detected_before_an_inherited_claude_session(self):
        env = {"ANTIGRAVITY_AGENT": "1", "ANTIGRAVITY_CONVERSATION_ID": "conv-2",
               "CLAUDE_CODE_SESSION_ID": "11111111-2222-3333-4444-555555555555"}
        with unittest.mock.patch.dict(os.environ, env):
            self.assertEqual(self.discuss.detect_main(self.root, None),
                             ("antigravity", "conv-2"))

    def test_open_starts_an_agy_popup_on_its_own_session_file(self):
        base = self.root / "wt"
        base.mkdir()
        self.transcript("conv-2", {"type": "USER_INPUT", "content": "hi"})
        out = io_capture(lambda: self.discuss.main(
            ["open", "--base", str(base), "--topic", "the cache", "--session", "conv-2",
             "--dry-run"]), {"ANTIGRAVITY_AGENT": "1"})
        state = json.loads(out)
        folder = base.resolve() / ".task-discuss"
        self.assertEqual((state["harness"], state["popup_harness"]), ("antigravity", "antigravity"))
        self.assertEqual(state["popup_session_file"], str(folder / "1.agy-session"))
        self.assertTrue(state["main_transcript"].endswith("conv-2/.system_generated/logs/"
                                                          "transcript_full.jsonl"))
        command = state["command"]
        self.assertTrue(command.startswith("exec zsh -lc "))
        self.assertIn(str(ENSURE_AGY), command)
        self.assertIn("--require-login", command)
        self.assertIn(f"AGY_SESSION_FILE={folder / '1.agy-session'}", command)
        self.assertIn("-u PAIR_BASE -u PAIR_ROLE ", command)
        settings = folder / "1.agy-settings.json"
        self.assertIn(f"--settings {settings} -i ", command)
        self.assertEqual(json.loads(settings.read_text())["trustedWorkspaces"][0],
                         os.path.realpath(os.getcwd()))
        self.assertIn(f"-i 'State: {folder / '1.json'}. Topic: the cache.", command.replace("'\"'\"'", "'"))
        self.assertIn(str(self.discuss.POPUP_PROMPT), command)

    def test_the_wrap_up_runs_a_headless_agy_and_keeps_the_record_from_its_heading(self):
        fake = self.root / "agy-bin"
        fake.write_text("#!/bin/sh\nprintf '%s' \"$*\" > \"$(dirname \"$0\")/argv\"\n"
                        "env | cut -d= -f1 > \"$(dirname \"$0\")/env\"\n"
                        "printf '{\"response\": \"> quoted prompt\\\\n\\\\n# Discussion #1 - x\\\\n\\\\n"
                        "## Action points\\\\nNone.\"}'\n")
        fake.chmod(fake.stat().st_mode | stat.S_IEXEC)
        ensure = self.root / "ensure.sh"
        ensure.write_text(f"#!/bin/sh\necho {fake}\n")
        actions = self.root / "1.md"
        state = {"n": 1, "actions": str(actions), "popup_harness": "antigravity"}
        # the main agy's commands carry its pair role; the summary must not run as that role
        role_env = {"PAIR_BASE": "/b", "PAIR_ROLE": "writer", "AGY_SESSION_FILE": "/b/s",
                    "ANTIGRAVITY_AGENT": "1", "ANTIGRAVITY_CONVERSATION_ID": "c"}
        with unittest.mock.patch.object(self.discuss, "AGY_ENSURE", ensure), \
                unittest.mock.patch.dict(os.environ, role_env):
            self.discuss.write_record(state, [("user", "keep it"), ("assistant", "ok")])
        self.assertEqual(actions.read_text(), "# Discussion #1 - x\n\n## Action points\nNone.\n")
        self.assertFalse(set(role_env) & set((self.root / "env").read_text().split()))
        argv = (self.root / "argv").read_text()
        self.assertTrue(argv.startswith("-p Below is a side discussion"))
        self.assertTrue(argv.endswith("--output-format json --print-timeout 5m "
                                      "--disable-slash-commands"))

    def test_the_popup_chat_comes_from_the_popup_session_file(self):
        self.transcript("conv-p",
                        {"type": "USER_INPUT", "content": "<USER_REQUEST>\nState: /x/1.json. "
                                                          "Topic: y\n</USER_REQUEST>"},
                        {"type": "USER_INPUT", "content": "<USER_REQUEST>\nkeep it\n</USER_REQUEST>"})
        session_file = self.root / "1.agy-session"
        session_file.write_text("conv-p\n")
        chat = self.discuss.popup_chat({"popup_harness": "antigravity",
                                        "popup_session_file": str(session_file)})
        self.assertEqual(chat, [("user", "keep it")])


def io_capture(call, env):
    """The stdout of `call()` with `env` added to the environment."""
    import contextlib as _contextlib
    import io as _io
    out = _io.StringIO()
    clean = {name: "" for name in HARNESS_ENV}
    with unittest.mock.patch.dict(os.environ, {**clean, **env}), _contextlib.redirect_stdout(out):
        code = call()
    if code:
        raise AssertionError(f"exit {code}")
    return out.getvalue()

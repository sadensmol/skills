#!/usr/bin/env python3
"""Create and inspect a workspace folder's local .workspace/ (never committed).

Usage:
  workspace.py init --folder DIR --name NAME --email EMAIL --user-name "FULL NAME"
      create DIR/.workspace/ (700) with settings.json, workspace.json, private-names.txt and
      projects/ (files 600); register the Linear MCP server linear-NAME in DIR/.mcp.json and
      enable it in DIR/.claude/settings.local.json; add .workspace/ to .git/info/exclude when
      DIR is a git repository. Existing files and keys are kept, never overwritten.
  workspace.py set --folder DIR [--file settings|workspace] <dotted.key> <value>
      set one key of DIR/.workspace/settings.json (default) or workspace.json
      (value parsed as JSON when it parses); a missing .workspace/ (700) or file (600) is created
  workspace.py status --folder DIR
      one line per setup item: "ok <item>" or "missing <item>"; exit 0 either way
  workspace.py register --folder DIR [--name NAME]
      record DIR as the base directory of the workspace: settings.json base_dir (when the registry
      exists) and the local index ~/.agents/sadensmol-workspaces.json (agterm workspace name -> DIR).
      NAME defaults to settings.json agterm_workspace.
  workspace.py base [--name NAME]
      print the base directory of a workspace: NAME from the index; else the registry above the current
      directory; else the index entry of the agterm workspace of this session ($AGTERM_WORKSPACE_ID)
  workspace.py hook
      install the agterm hook that opens every new shell session in its workspace's base directory
  workspace.py session-home
      the hook itself (agterm runs it on session.created): a new plain shell of a registered workspace
      whose folder is outside the base directory is moved there (restarted in Live sessions mode, else
      a cd is typed into the fresh shell); programs and remote rows are left alone

Every workspace has one base directory: its projects live inside it, and its sessions open in it.

Values are never printed; only key names and states. Exit 1 on any error, with the reason.
"""

import argparse
import json
import os
import shlex
import subprocess
import sys
import tempfile
import time

PHASES = ["todo", "planning", "implementing", "qa", "review", "pr", "blocked", "done", "canceled"]
LINEAR_URL = "https://mcp.linear.app/mcp"
INDEX = os.environ.get("SADENSMOL_WORKSPACES") or os.path.join(os.path.expanduser("~"), ".agents", "sadensmol-workspaces.json")
HOOK_KIND = "session.created"
SHELLS = {"zsh", "bash", "fish", "sh"}


def fail(msg):
    print(f"ERROR: {msg}", file=sys.stderr)
    sys.exit(1)


def read_json(path, default):
    if not os.path.exists(path):
        return default
    try:
        with open(path) as f:
            return json.load(f)
    except json.JSONDecodeError as e:
        fail(f"{path} is not valid JSON: {e}")


def write_json(path, data, mode):
    d = os.path.dirname(path)
    fd, tmp = tempfile.mkstemp(dir=d, prefix=".tmp.", suffix=".json")
    with os.fdopen(fd, "w") as f:
        json.dump(data, f, indent=2)
        f.write("\n")
    os.chmod(tmp, mode)
    os.replace(tmp, path)


def keep(obj, dotted, value):
    keys = dotted.split(".")
    for k in keys[:-1]:
        obj = obj.setdefault(k, {})
    obj.setdefault(keys[-1], value)


def lookup(obj, dotted):
    for k in dotted.split("."):
        if not isinstance(obj, dict) or k not in obj:
            return None
        obj = obj[k]
    return obj


def inside(path, base):
    path, base = os.path.realpath(path), os.path.realpath(base)
    return path == base or path.startswith(base + os.sep)


def agtermctl(*args):
    cmd = ["agtermctl", *args]
    socket = os.environ.get("AGT_SOCKET") or os.environ.get("AGTERM_SOCKET")
    if socket:
        cmd += ["--socket", socket]
    r = subprocess.run(cmd, capture_output=True, text=True)
    if r.returncode != 0:
        fail(f"agtermctl {' '.join(args)}: {r.stderr.strip() or r.stdout.strip()}")
    return r.stdout


def register(folder, name):
    p = paths(folder)
    if os.path.exists(p["settings"]):
        settings = read_json(p["settings"], {})
        name = name or settings.get("agterm_workspace")
        settings["base_dir"] = folder
        write_json(p["settings"], settings, 0o600)
    if not name:
        fail(f"no workspace name: pass --name, or set agterm_workspace in {p['settings']}")
    os.makedirs(os.path.dirname(INDEX), exist_ok=True)
    index = read_json(INDEX, {})
    index[name] = folder
    write_json(INDEX, index, 0o600)
    return name


def paths(folder):
    ws = os.path.join(folder, ".workspace")
    return {
        "ws": ws,
        "settings": os.path.join(ws, "settings.json"),
        "workspace": os.path.join(ws, "workspace.json"),
        "names": os.path.join(ws, "private-names.txt"),
        "projects": os.path.join(ws, "projects"),
        "mcp": os.path.join(folder, ".mcp.json"),
        "claude_local": os.path.join(folder, ".claude", "settings.local.json"),
    }


def cmd_init(a):
    folder = os.path.abspath(os.path.expanduser(a.folder))
    os.makedirs(folder, exist_ok=True)
    p = paths(folder)
    os.makedirs(p["ws"], mode=0o700, exist_ok=True)
    os.chmod(p["ws"], 0o700)
    os.makedirs(p["projects"], mode=0o700, exist_ok=True)

    server = f"linear-{a.name}"
    auth = os.path.join("~", ".mcp-auth", a.name)

    settings = read_json(p["settings"], {})
    keep(settings, "company", a.name)
    keep(settings, "agterm_workspace", a.name)
    write_json(p["settings"], settings, 0o600)
    register(folder, settings["agterm_workspace"])

    ws = read_json(p["workspace"], {})
    keep(ws, "user.email", a.email)
    keep(ws, "user.name", a.user_name)
    keep(ws, "linear.server", server)
    keep(ws, "linear.authStore", auth)
    keep(ws, "linear.mcpConfig", p["mcp"])
    keep(ws, "browser.server", f"playwright-{a.name}")
    keep(ws, "opencode.mcp.linear", {
        "type": "local",
        "command": ["npx", "-y", "mcp-remote", LINEAR_URL, "--auth-timeout", "600"],
        "environment": {"MCP_REMOTE_CONFIG_DIR": "{env:HOME}/.mcp-auth/" + a.name},
        "enabled": True,
    })
    write_json(p["workspace"], ws, 0o600)

    names = []
    if os.path.exists(p["names"]):
        with open(p["names"]) as f:
            names = [line.strip() for line in f if line.strip()]
    if a.name not in names:
        names.append(a.name)
    with open(p["names"], "w") as f:
        f.write("\n".join(names) + "\n")
    os.chmod(p["names"], 0o600)

    mcp = read_json(p["mcp"], {})
    mcp.setdefault("mcpServers", {}).setdefault(server, {
        "type": "stdio",
        "command": "npx",
        "args": ["-y", "mcp-remote", LINEAR_URL, "--auth-timeout", "600"],
        "env": {"MCP_REMOTE_CONFIG_DIR": os.path.expanduser(auth)},
    })
    write_json(p["mcp"], mcp, 0o644)

    os.makedirs(os.path.dirname(p["claude_local"]), exist_ok=True)
    local = read_json(p["claude_local"], {})
    enabled = local.setdefault("enabledMcpjsonServers", [])
    if server not in enabled:
        enabled.append(server)
    write_json(p["claude_local"], local, 0o644)

    git = subprocess.run(["git", "-C", folder, "rev-parse", "--git-dir"], capture_output=True, text=True)
    if git.returncode == 0:
        exclude = os.path.join(folder, git.stdout.strip(), "info", "exclude")
        os.makedirs(os.path.dirname(exclude), exist_ok=True)
        lines = open(exclude).read().splitlines() if os.path.exists(exclude) else []
        if ".workspace/" not in lines:
            with open(exclude, "a") as f:
                f.write(".workspace/\n")
    print("OK")


def cmd_set(a):
    p = paths(os.path.abspath(os.path.expanduser(a.folder)))
    path = p[a.file]
    # A missing .workspace/ or file is created, never an error.
    os.makedirs(p["ws"], mode=0o700, exist_ok=True)
    settings = read_json(path, {})
    try:
        value = json.loads(a.value)
    except json.JSONDecodeError:
        value = a.value
    obj = settings
    keys = a.key.split(".")
    for k in keys[:-1]:
        obj = obj.setdefault(k, {})
    obj[keys[-1]] = value
    write_json(path, settings, 0o600)
    print(f"set {a.key}")


def cmd_status(a):
    folder = os.path.abspath(os.path.expanduser(a.folder))
    p = paths(folder)

    def line(ok, item):
        print(f"{'ok' if ok else 'missing'} {item}")

    line(os.path.isdir(p["ws"]) and (os.stat(p["ws"]).st_mode & 0o077) == 0, ".workspace/ (mode 700)")
    ws = read_json(p["workspace"], {})
    for key in ("user.email", "user.name", "linear.server", "linear.authStore", "linear.mcpConfig", "browser.server"):
        line(bool(lookup(ws, key)), f"workspace.json {key}")
    server = lookup(ws, "linear.server")
    mcp = read_json(p["mcp"], {})
    line(bool(server) and server in mcp.get("mcpServers", {}), ".mcp.json Linear server")
    s = read_json(p["settings"], {})
    for key in ("company", "agterm_workspace", "slack.workspace", "linear.workspace", "linear.team", "linear.default_label"):
        line(bool(lookup(s, key)), f"settings.json {key}")
    for ph in PHASES:
        line(bool(lookup(s, f"linear.statuses.{ph}")), f"settings.json linear.statuses.{ph}")
    line(s.get("base_dir") == folder, "settings.json base_dir (this folder)")
    line(read_json(INDEX, {}).get(s.get("agterm_workspace")) == folder, f"{INDEX} entry (this folder)")
    line(hook_installed(), "agterm hook: new sessions open in the base directory")


def cmd_register(a):
    folder = os.path.abspath(os.path.expanduser(a.folder))
    if not os.path.isdir(folder):
        fail(f"{folder} is not a folder")
    print(f"registered {register(folder, a.name)}")


def cmd_base(a):
    index = read_json(INDEX, {})
    if a.name:
        if a.name not in index:
            fail(f"workspace {a.name} has no entry in {INDEX}: run workspace.py register")
        print(index[a.name])
        return
    d = os.getcwd()
    while True:
        settings = os.path.join(d, ".workspace", "settings.json")
        if os.path.exists(settings):
            print(read_json(settings, {}).get("base_dir") or d)
            return
        parent = os.path.dirname(d)
        if parent == d:
            break
        d = parent
    wid = os.environ.get("AGTERM_WORKSPACE_ID")
    if wid:
        tree = json.loads(agtermctl("tree", "--json"))["result"]["tree"]
        for w in tree.get("workspaces", []):
            if w.get("id") == wid and w.get("name") in index:
                print(index[w["name"]])
                return
    fail(f"no base directory: no .workspace/ above {os.getcwd()} and no {INDEX} entry for this agterm workspace")


def hooks_path():
    return json.loads(agtermctl("hooks", "list", "--json"))["result"]["hooks"]["path"]


def hook_line():
    return f"on {HOOK_KIND} python3 -I '{os.path.realpath(__file__)}' session-home"


def hook_installed():
    try:
        r = subprocess.run(["agtermctl", "hooks", "list", "--json"], capture_output=True, text=True)
        path = json.loads(r.stdout)["result"]["hooks"]["path"]
        return os.path.exists(path) and hook_line() in open(path).read().splitlines()
    except (OSError, ValueError, KeyError):
        return False


def cmd_hook(a):
    path = hooks_path()
    lines = open(path).read().splitlines() if os.path.exists(path) else []
    if hook_line() not in lines:
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "a") as f:
            f.write(hook_line() + "\n")
    agtermctl("hooks", "reload")
    print(f"hook installed in {path}")


def cmd_session_home(a):
    sys.stdin.read()
    sid, wid = os.environ.get("AGT_SESSION_ID"), os.environ.get("AGT_WORKSPACE_ID")
    if not sid:
        return
    index = read_json(INDEX, {})
    tree = json.loads(agtermctl("tree", "--json"))["result"]["tree"]
    for w in tree.get("workspaces", []):
        if wid and w.get("id") != wid:
            continue
        base = index.get(w.get("name"))
        node = find_node(w, sid)
        if not base or node is None:
            continue
        cwd = node.get("cwd") or ""
        # a program (its argv is known at once) or a remote row keeps its folder; a plain shell has none
        if node.get("remoteHost") or node.get("foreground") or (cwd and inside(cwd, base)):
            return
        move_shell(sid, base)
        return


def move_shell(sid, base):
    """Restart the shell in base (Live sessions mode); else type the cd into the fresh shell."""
    socket = os.environ.get("AGT_SOCKET") or os.environ.get("AGTERM_SOCKET")
    sock = ["--socket", socket] if socket else []
    line = f"cd {shlex.quote(base)}"
    r = subprocess.run(["agtermctl", "session", "restart", "--target", sid, "--pane", "left", "--command", line, *sock],
                       capture_output=True, text=True)
    if r.returncode == 0:
        return
    # the leading space keeps the line out of the shell history; the surface may need a moment
    for _ in range(20):
        r = subprocess.run(["agtermctl", "session", "type", f" {line} && clear\n", "--target", sid, "--pane", "left", *sock],
                           capture_output=True, text=True)
        if r.returncode == 0:
            return
        time.sleep(0.25)
    fail(f"cannot move session {sid} into {base}: {r.stderr.strip() or r.stdout.strip()}")


def find_node(obj, sid):
    if isinstance(obj, dict):
        if obj.get("id") == sid:
            return obj
        obj = list(obj.values())
    if isinstance(obj, list):
        for v in obj:
            found = find_node(v, sid)
            if found is not None:
                return found
    return None


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    i = sub.add_parser("init")
    i.add_argument("--folder", required=True)
    i.add_argument("--name", required=True)
    i.add_argument("--email", required=True)
    i.add_argument("--user-name", required=True)
    s = sub.add_parser("set")
    s.add_argument("--folder", required=True)
    s.add_argument("--file", choices=["settings", "workspace"], default="settings")
    s.add_argument("key")
    s.add_argument("value")
    st = sub.add_parser("status")
    st.add_argument("--folder", required=True)
    r = sub.add_parser("register")
    r.add_argument("--folder", required=True)
    r.add_argument("--name")
    b = sub.add_parser("base")
    b.add_argument("--name")
    sub.add_parser("hook")
    sub.add_parser("session-home")
    a = ap.parse_args()
    {"init": cmd_init, "set": cmd_set, "status": cmd_status, "register": cmd_register, "base": cmd_base,
     "hook": cmd_hook, "session-home": cmd_session_home}[a.cmd](a)


if __name__ == "__main__":
    main()

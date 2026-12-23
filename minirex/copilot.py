#!/usr/bin/env python3
"""
copilot: minirex in the browser. Claude Code on the left (xterm.js), the artifact it is
working on on the right.

    browser ── HTTP / WebSocket ──► copilot ── unix socket ──► minirex daemon ── PTY ──► claude
                                       │                            │ (owns every process)
                                       └── /proxy/<port>/ ── TCP ──► the app's services (preview,
                                                                     code browser, tkt), dev servers…

copilot is just another minirex client, like `minirex attach`, with a browser instead of a
terminal. It never parses the terminal stream: PTY bytes go to xterm.js untouched, and
xterm.js is the one terminal emulator in the path. Multiplexing other streams needs no
help from minirex either: copilot runs next to the daemon, so it dials the ports that
minirex's `watch` op reports and splices bytes (HTTP, WebSocket, anything).

Apps are directories with an app.json, or repositories added with `--code`; `minirex app
add|rm|ls` keeps the list (in ~/.minirex/copilot.json), and --apps replaces it for one run.
An app's services (its "preview", and the servers in "services") each run as a minirex
session and show as named tabs on the right. Opening an app attaches to its running
Claude session or starts one; the browser only ever gets Claude, never a shell. Each
conversation is its own minirex session started with `claude --session-id <uuid>`, so past
conversations can be reopened from the web with `claude --resume <uuid>`.

    minirex copilot [--port 7777] [--bind 127.0.0.1] [--apps DIR ...]

Standard library only, plus the rest of the minirex package.
"""

import argparse
import asyncio
import base64
import hashlib
import json
import os
import re
import secrets
import shlex
import struct
import sys
import urllib.parse
import uuid
from http import HTTPStatus

from . import apps as registry
from . import core as mrx

HERE = os.path.dirname(os.path.abspath(__file__))

WEB_PAGE = os.path.join(HERE, "web", "copilot.html")
ICON = os.path.join(HERE, "web", "icon.svg")
COOKIE = "minirex_copilot"
CLAUDE_HOME = os.environ.get("CLAUDE_CONFIG_DIR") or os.path.join(os.path.expanduser("~"), ".claude")
MAX_WS_MESSAGE = 4 * 1024 * 1024
MAX_BODY = 1024 * 1024
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


class Config:
    apps = None           # --apps paths, replacing the configured list (minirex app ...)
    agent = None          # argv overriding every app's agent (tests use a fake one)
    token = None          # None = no auth


class CopilotError(Exception):
    pass


def log(msg):
    mrx.log("copilot: " + msg)


def clamp(v, lo, hi, default):
    try:
        return max(lo, min(hi, int(v)))
    except (TypeError, ValueError):
        return default


def is_uuid(s):
    try:
        return str(uuid.UUID(s)) == s
    except (TypeError, ValueError, AttributeError):
        return False


# ---------------------------------------------------------------------------
# Apps: see apps.py. Re-read on every request, so `minirex app add` needs no restart.
# ---------------------------------------------------------------------------
def load_apps():
    return registry.load_apps(registry.sources(Config.apps))[0]


def agent_argv(app):
    """The agent's command: app.json "agent" (or copilot's --agent), then the flags that load the
    app's "plugins" and "channels". Those two keys don't depend on the agent; each agent has its
    own way of spelling them on its command line (AGENT_EXTENSIONS)."""
    argv = list(Config.agent or app.get("agent") or ["claude"])
    if app.get("plugins") or app.get("channels"):
        kind = os.path.basename(str((app.get("agent") or ["claude"])[0]))
        if kind not in AGENT_EXTENSIONS:
            raise CopilotError(f'{app["name"]}: app.json "plugins" and "channels" need the claude agent, not {kind!r}')
        argv += AGENT_EXTENSIONS[kind](app)
    return argv


PLUGIN_NAME = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")


def app_plugins(app):
    """app.json "plugins": folders relative to the app directory, each a Claude Code plugin
    (.claude-plugin/plugin.json). -> [(name, folder)], named by the manifest as Claude Code names them."""
    found = []
    plugins = app.get("plugins") or []
    if not isinstance(plugins, list):
        raise CopilotError(f'{app["name"]}: app.json "plugins" must be a list of folders')
    for rel in plugins:
        if not isinstance(rel, str) or not rel.strip():
            raise CopilotError(f'{app["name"]}: app.json "plugins" lists folders, not {rel!r}')
        folder = os.path.realpath(os.path.join(app["dir"], os.path.expanduser(rel)))
        try:
            with open(os.path.join(folder, ".claude-plugin", "plugin.json")) as f:
                name = json.load(f).get("name") or os.path.basename(folder)
        except (OSError, ValueError, AttributeError):
            raise CopilotError(f'{app["name"]}: plugin {rel!r} has no readable .claude-plugin/plugin.json') from None
        if not isinstance(name, str) or not PLUGIN_NAME.match(name):
            raise CopilotError(f'{app["name"]}: plugin {rel!r}: bad name {name!r}')
        found.append((name, folder))
    return found


def claude_extensions(app):
    """Claude Code's flags for "plugins" and "channels". --plugin-dir loads a plugin for this
    session only: nothing is installed, and Claude names it <name>@inline. A channel is one of
    those plugins whose MCP server pushes events into the conversation. It isn't on Anthropic's
    channel allowlist, so it needs the development flag, and Claude asks the user to confirm
    that once, in the terminal, whenever a conversation starts or resumes."""
    plugins = app_plugins(app)
    names = [name for name, _ in plugins]
    channels = app.get("channels") or []
    if not isinstance(channels, list):
        raise CopilotError(f'{app["name"]}: app.json "channels" must be a list of plugin names')
    for c in channels:
        if c not in names:
            raise CopilotError(f'{app["name"]}: channel {c!r} isn\'t one of the app\'s plugins ({", ".join(names) or "none"})')
    flags = [flag for _, folder in plugins for flag in ("--plugin-dir", folder)]
    if channels:
        flags += ["--dangerously-load-development-channels", *(f"plugin:{c}@inline" for c in channels)]
    return flags


AGENT_EXTENSIONS = {"claude": claude_extensions}    # agent -> its flags for app.json "plugins"/"channels"


def service_argv(app, argv):
    """`minirex ...` runs this same minirex (installed or not); `python3` runs copilot's Python;
    a relative path such as bin/tkt is relative to the app directory."""
    argv = [str(a) for a in argv]
    if argv[0] == "minirex":
        argv[:1] = [sys.executable, mrx.MAIN_PY]
    elif argv[0] in ("python", "python3"):
        argv[0] = sys.executable
    elif "/" in argv[0] and not os.path.isabs(argv[0]):
        argv[0] = os.path.join(app["dir"], argv[0])
    return argv


def app_services(app):
    """[(name, argv)] in tab order: app.json's "preview" (named preview), then its "services":
    [{"name": "tickets", "run": ["bin/tkt", "serve"], "if": "bin/tkt"}] ("if": only when that
    path exists in the app directory). Each runs as its own session, with PORT=0."""
    specs = [{"name": "preview", "run": app["preview"]}] if app.get("preview") else []
    specs += [x for x in app.get("services") or [] if isinstance(x, dict)]
    out, seen = [], set()
    for x in specs:
        name, argv = str(x.get("name") or ""), x.get("run")
        if not registry.APP_NAME.match(name) or name in seen or not isinstance(argv, list) or not argv:
            continue
        if x.get("if") and not os.path.exists(os.path.join(app["dir"], str(x["if"]))):
            continue
        seen.add(name)
        out.append((name, service_argv(app, argv)))
    return out


def service_of(s):
    """The service a session runs, or None (an agent). Copilot 0.3 called its one service's role "preview"."""
    meta = s.get("meta") or {}
    return meta.get("service") or ("preview" if meta.get("role") == "preview" else None)


# If the daemon was started from inside a Claude Code session, its environment carries that
# session's identity. A Claude launched with those set thinks it is nested inside the other
# one, so strip them. Auth and config variables (ANTHROPIC_*, CLAUDE_CODE_USE_BEDROCK...) stay.
CLAUDE_SESSION_MARKERS = [
    "CLAUDECODE", "CLAUDE_PID", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
    "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
    "CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_STARTER_READS_FOLDER_SETTINGS",
]
DAEMON_MIN_VERSION = (0, 2)


def session_env(extra=None):
    env = {"TERM": "xterm-256color", "COLORTERM": "truecolor", "MINIREX_COPILOT": "1",
           "LANG": os.environ.get("LANG") or "C.UTF-8"}
    if "LC_ALL" in os.environ:
        env["LC_ALL"] = os.environ["LC_ALL"]
    env.update(extra or {})
    return env


# ---------------------------------------------------------------------------
# Past conversations: Claude Code keeps one transcript per conversation in
# ~/.claude/projects/<cwd with non-alphanumerics replaced by ->/<session uuid>.jsonl
# ---------------------------------------------------------------------------
_conv_cache = {}


def claude_project_dir(path):
    return os.path.join(CLAUDE_HOME, "projects", re.sub(r"[^A-Za-z0-9]", "-", path))


def _prompt_text(content):
    if isinstance(content, list):
        content = next((b.get("text") for b in content
                        if isinstance(b, dict) and b.get("type") == "text"
                        and not str(b.get("text", "")).lstrip().startswith("<")), None)
    if not isinstance(content, str):
        return None
    text = " ".join(content.split())
    if not text or text.startswith("<"):        # <command-name>, <local-command-stdout>, reminders...
        return None
    return text[:200]


def _read_transcript(path):
    """Title and first prompt of one transcript, reading only its head and tail."""
    size = os.path.getsize(path)
    with open(path, "rb") as f:
        chunks = [f.read(256 * 1024)]
        if size > len(chunks[0]):
            f.seek(max(len(chunks[0]), size - 512 * 1024))
            chunks.append(f.read())
    first, titles = None, {}
    for chunk in chunks:
        for line in chunk.split(b"\n"):
            if not line.startswith(b"{"):
                continue
            try:
                rec = json.loads(line)
            except ValueError:                   # a line cut at a chunk boundary
                continue
            kind = str(rec.get("type", ""))
            if kind == "user" and first is None and not rec.get("isMeta") and not rec.get("isSidechain"):
                first = _prompt_text((rec.get("message") or {}).get("content"))
            elif kind == "summary" and isinstance(rec.get("summary"), str):
                titles["summary"] = rec["summary"]
            elif kind.endswith("title"):         # custom-title (/rename, --name), ai-title
                for k, v in rec.items():
                    if k.lower().endswith("title") and isinstance(v, str) and v:
                        titles[kind] = v
    title = (titles.pop("custom-title", None) or titles.pop("ai-title", None)
             or titles.pop("summary", None) or next(iter(titles.values()), None) or first)
    return {"title": title, "has_prompt": first is not None}


def list_conversations(app):
    d = claude_project_dir(app["dir"])
    try:
        names = os.listdir(d)
    except OSError:
        return []
    out = []
    for n in names:
        cid = n[:-6]
        if not (n.endswith(".jsonl") and is_uuid(cid)):
            continue
        path = os.path.join(d, n)
        try:
            st = os.stat(path)
            key = (st.st_mtime_ns, st.st_size)
            cached = _conv_cache.get(path)
            if not cached or cached[0] != key:
                cached = _conv_cache[path] = (key, _read_transcript(path))
        except OSError:
            continue
        info = cached[1]
        if info["has_prompt"]:                   # nothing to resume in an empty conversation
            out.append({"id": cid, "title": info["title"], "updated": st.st_mtime})
    out.sort(key=lambda c: -c["updated"])
    return out


async def conversations(app):
    return await asyncio.get_running_loop().run_in_executor(None, list_conversations, app)


# ---------------------------------------------------------------------------
# Talking to the minirex daemon
# ---------------------------------------------------------------------------
async def open_daemon():
    try:
        return await asyncio.open_unix_connection(mrx.SOCK_PATH)
    except OSError:
        pass
    try:
        await asyncio.get_running_loop().run_in_executor(None, mrx.ensure_daemon)
    except SystemExit as e:                     # ensure_daemon exits the CLI on failure
        raise CopilotError(str(e)) from None
    return await asyncio.open_unix_connection(mrx.SOCK_PATH)


async def daemon_call(req):
    reader, writer = await open_daemon()
    try:
        writer.write(mrx.jpack(mrx.T_REQ, req))
        await writer.drain()
        _, data = await mrx.read_frame(reader)
        return json.loads(data)
    finally:
        writer.close()


def is_ours(s, app_name=None):
    meta = s.get("meta") or {}
    return bool(meta.get("copilot")) and (app_name is None or meta.get("app") == app_name)


async def app_sessions(app_name):
    resp = await daemon_call({"op": "ls"})
    return [s for s in resp.get("sessions", []) if is_ours(s, app_name)]


class Fleet:
    """Live view of copilot's sessions and their listening ports, fed by the daemon's
    `watch` stream. Browsers get pushed port changes; the proxy uses it as its allowlist."""

    def __init__(self):
        self.sessions = {}
        self.listeners = {}     # app name -> set of callbacks

    @staticmethod
    def exposed(s):
        """Ports worth showing: everything a service session listens on, and whatever servers
        the agent *starts* (its child processes). Never the agent process's own sockets:
        Claude Code listens on localhost for its own purposes."""
        role = (s.get("meta") or {}).get("role")
        return [p for p in s.get("ports") or [] if not (role == "agent" and p.get("pid") == s.get("pid"))]

    def ports(self, app_name):
        """Services first, in the app's order, labelled with their names; then the agent's servers."""
        out = []
        for s in self.sessions.values():
            if is_ours(s, app_name):
                svc = service_of(s)
                for p in self.exposed(s):
                    out.append({"port": p["port"], "cmd": p.get("cmd", ""), "session": s["name"],
                                "role": "service" if svc else s["meta"].get("role"), "name": svc,
                                "order": s["meta"].get("order", 0)})
        out.sort(key=lambda p: (p["name"] is None, p["order"], p["port"]))
        return out

    def target(self, port):
        for s in self.sessions.values():
            if is_ours(s):
                for p in self.exposed(s):
                    if p["port"] == port:
                        return p
        return None

    def listen(self, app_name, cb):
        self.listeners.setdefault(app_name, set()).add(cb)

    def unlisten(self, app_name, cb):
        self.listeners.get(app_name, set()).discard(cb)

    def _changed(self, session=None):
        if session is not None and not is_ours(session):
            return
        apps = [session["meta"]["app"]] if session is not None else list(self.listeners)
        for a in apps:
            for cb in list(self.listeners.get(a, ())):
                cb()

    async def run(self):
        while True:
            writer = None
            try:
                reader, writer = await open_daemon()
                writer.write(mrx.jpack(mrx.T_REQ, {"op": "watch"}))
                _, data = await mrx.read_frame(reader)
                self.sessions = {s["name"]: s for s in json.loads(data).get("sessions", [])}
                self._changed()
                while True:
                    t, data = await mrx.read_frame(reader)
                    if t != mrx.T_INFO:
                        continue
                    ev = json.loads(data)
                    kind, s = ev.get("event"), None
                    if kind == "new":
                        s = self.sessions[ev["session"]["name"]] = ev["session"]
                    elif kind == "exit":
                        s = self.sessions.pop(ev.get("session"), None)
                    elif kind == "ports":
                        s = self.sessions.get(ev.get("session"))
                        if s is not None:
                            s["ports"] = ev.get("ports") or []
                    if s is not None:
                        self._changed(s)
            except (OSError, asyncio.IncompleteReadError, ValueError, KeyError, CopilotError) as e:
                log(f"daemon watch lost ({e!r}); retrying")
            finally:
                if writer:
                    writer.close()
            self.sessions = {}
            self._changed()
            await asyncio.sleep(1)


FLEET = Fleet()


async def ensure_agent(app, conv, rows, cols):
    """Find or start the Claude session for an app + conversation -> (session name, conversation id).
    conv: "" = the app's most recent live conversation (else a new one), "new", or a conversation uuid."""
    live = [s for s in await app_sessions(app["name"]) if s["meta"].get("role") == "agent"]
    if conv in ("", "latest"):
        if live:
            s = max(live, key=lambda s: s.get("created", 0))
            return s["name"], s["meta"]["conv"]
        conv = "new"
    if conv == "new":
        conv = str(uuid.uuid4())
        extra = ["--session-id", conv]
    else:
        if not is_uuid(conv):                   # never let a URL inject CLI flags
            raise CopilotError("bad conversation id")
        hit = next((s for s in live if s["meta"].get("conv") == conv), None)
        if hit:
            return hit["name"], conv
        if not any(c["id"] == conv for c in await conversations(app)):
            raise CopilotError("this conversation has no saved messages to resume")
        extra = ["--resume", conv]
    name = f"cp-{app['name']}-{conv[:8]}"
    env = {}
    if app.get("kind") == "code" and "TKT_ACTOR" not in os.environ:
        env["TKT_ACTOR"] = f"claude-{conv[:8]}"     # tkt records who changed a ticket; one name per conversation
    argv = agent_argv(app) + extra
    resp = await daemon_call({"op": "new", "name": name, "argv": argv, "cwd": app["dir"],
                              "env": session_env(env), "unset": CLAUDE_SESSION_MARKERS, "rows": rows, "cols": cols,
                              "meta": {"copilot": 1, "app": app["name"], "role": "agent", "conv": conv}})
    if not resp.get("ok") and "exists" not in str(resp.get("error")):
        raise CopilotError(resp.get("error") or "could not start the session")
    log(f"{app['name']}: started {name}: {' '.join(argv)}")
    return name, conv


_setup_locks = {}


async def ensure_setup(app, notify):
    """First-run setup from app.json, e.g. {"unless": "node_modules", "run": ["npm", "install"]}:
    run once, in the app directory, before Claude or the preview start (an MCP server that
    Claude launches may need the dependencies)."""
    setup = app.get("setup") or {}
    argv, marker = list(setup.get("run") or []), setup.get("unless")
    if not argv or not marker:
        return
    lock = _setup_locks.setdefault(app["name"], asyncio.Lock())
    async with lock:
        if os.path.exists(os.path.join(app["dir"], marker)):
            return
        notify(f"First run: {' '.join(argv)} (this can take a minute)…")
        log(f"{app['name']}: setup: {' '.join(argv)}")
        try:
            proc = await asyncio.create_subprocess_exec(*argv, cwd=app["dir"], stdin=asyncio.subprocess.DEVNULL,
                                                        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT)
            out, _ = await asyncio.wait_for(proc.communicate(), 600)
        except FileNotFoundError:
            raise CopilotError(f"setup needs `{argv[0]}`, which isn't installed") from None
        except asyncio.TimeoutError:
            proc.kill()
            raise CopilotError(f"setup timed out: {' '.join(argv)}") from None
        if proc.returncode != 0 or not os.path.exists(os.path.join(app["dir"], marker)):
            tail = out.decode(errors="replace").strip().splitlines()[-8:]
            raise CopilotError(f"setup failed: {' '.join(argv)}\n" + "\n".join(tail))
        notify("Setup done.")


async def ensure_services(app):
    """Start the app's services that aren't running. One that exited starts again the next
    time the app is opened."""
    services = app_services(app)
    if not services:
        return
    running = {service_of(s) for s in await app_sessions(app["name"])}
    for i, (svc, argv) in enumerate(services):
        if svc in running:
            continue
        resp = await daemon_call({"op": "new", "name": f"cp-{app['name']}-{svc}", "argv": argv, "cwd": app["dir"],
                                  # TKT_THEME: tkt's board in copilot's colours. An env var, not
                                  # `--theme`: an older bin/tkt refuses unknown flags, ignores env vars.
                                  "env": session_env({"PORT": "0", "TKT_THEME": "dark"}), "rows": 24, "cols": 100,
                                  "meta": {"copilot": 1, "app": app["name"], "role": "service", "service": svc,
                                           "order": i}})
        if resp.get("ok"):
            log(f"{app['name']}: started {svc}: {' '.join(argv)}")
        else:
            log(f"{app['name']}: {svc} didn't start: {resp.get('error')}")


async def app_summary(app, live_sessions, limit=None):
    convs = await conversations(app)
    live = {s["meta"].get("conv"): s for s in live_sessions
            if is_ours(s, app["name"]) and s["meta"].get("role") == "agent"}
    for c in convs:
        s = live.pop(c["id"], None)
        c["live"], c["clients"] = bool(s), (s or {}).get("clients", 0)
    for cid, s in live.items():                 # live but no saved messages yet
        convs.append({"id": cid, "title": None, "updated": s.get("created", 0), "live": True,
                      "clients": s.get("clients", 0)})
    convs.sort(key=lambda c: (not c["live"], -c["updated"]))
    return {"name": app["name"], "title": app.get("title") or app["name"], "kind": app.get("kind"),
            "description": app.get("description", ""), "preview": bool(app_services(app)), "empty": app.get("empty"),
            "conversations": convs[:limit] if limit else convs, "total": len(convs)}


# ---------------------------------------------------------------------------
# Minimal HTTP/1.1 + WebSocket (RFC 6455) server
# ---------------------------------------------------------------------------
class Request:
    def __init__(self, method, target, header_items, reader, writer):
        self.method, self.reader, self.writer = method, reader, writer
        u = urllib.parse.urlsplit(target)
        self.path, self.rawquery = u.path, u.query
        self.query = {k: v[0] for k, v in urllib.parse.parse_qs(u.query).items()}
        self.header_items = header_items
        self.headers = {k.lower(): v for k, v in header_items}

    def respond(self, status, body=b"", ctype="text/plain; charset=utf-8", headers=None):
        if isinstance(body, str):
            body = body.encode()
        lines = [f"HTTP/1.1 {status} {HTTPStatus(status).phrase}", f"Content-Type: {ctype}",
                 f"Content-Length: {len(body)}", "Cache-Control: no-store", "Connection: close",
                 "X-Content-Type-Options: nosniff"]
        lines += [f"{k}: {v}" for k, v in (headers or {}).items()]
        self.writer.write(("\r\n".join(lines) + "\r\n\r\n").encode("latin-1") + body)

    def json(self, obj, status=200):
        self.respond(status, json.dumps(obj), "application/json")

    async def body(self):
        n = clamp(self.headers.get("content-length"), 0, MAX_BODY + 1, 0)
        if n > MAX_BODY:
            raise CopilotError("request body too large")
        return await self.reader.readexactly(n) if n else b""


OP_CONT, OP_TEXT, OP_BINARY, OP_CLOSE, OP_PING, OP_PONG = 0, 1, 2, 8, 9, 10


def unmask(data, mask):
    n = len(data)
    key = (mask * (n // 4 + 1))[:n]
    return (int.from_bytes(data, "little") ^ int.from_bytes(key, "little")).to_bytes(n, "little")


class WebSocket:
    def __init__(self, reader, writer):
        self.reader, self.writer = reader, writer
        self.closed = False

    @classmethod
    async def accept(cls, req):
        key = req.headers.get("sec-websocket-key", "")
        accept = base64.b64encode(hashlib.sha1((key + WS_GUID).encode()).digest()).decode()
        req.writer.write(("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
                          f"Sec-WebSocket-Accept: {accept}\r\n\r\n").encode())
        await req.writer.drain()
        return cls(req.reader, req.writer)

    def send(self, op, data):
        if self.closed or self.writer.transport.is_closing():
            self.closed = True
            return
        if self.writer.transport.get_write_buffer_size() > mrx.CLIENT_BUFFER_MAX:
            log("browser too slow; dropping it (it reconnects and gets a fresh snapshot)")
            self.close()
            return
        n = len(data)
        if n < 126:
            hdr = struct.pack("!BB", 0x80 | op, n)
        elif n < 65536:
            hdr = struct.pack("!BBH", 0x80 | op, 126, n)
        else:
            hdr = struct.pack("!BBQ", 0x80 | op, 127, n)
        self.writer.write(hdr + data)

    def send_json(self, obj):
        self.send(OP_TEXT, json.dumps(obj).encode())

    async def recv(self):
        """Next complete text/binary message as (opcode, bytes); None once the peer closes."""
        op, buf = None, bytearray()
        while True:
            b0, b1 = await self.reader.readexactly(2)
            n = b1 & 0x7F
            if n == 126:
                n = struct.unpack("!H", await self.reader.readexactly(2))[0]
            elif n == 127:
                n = struct.unpack("!Q", await self.reader.readexactly(8))[0]
            if n + len(buf) > MAX_WS_MESSAGE:
                raise ValueError("WebSocket message too large")
            mask = await self.reader.readexactly(4) if b1 & 0x80 else b""
            data = await self.reader.readexactly(n) if n else b""
            if mask:
                data = unmask(data, mask)
            opcode = b0 & 0x0F
            if opcode == OP_CLOSE:
                self.close()
                return None
            if opcode == OP_PING:
                self.send(OP_PONG, data)
                continue
            if opcode == OP_PONG:
                continue
            if opcode in (OP_TEXT, OP_BINARY):
                op, buf = opcode, bytearray(data)
            elif opcode == OP_CONT:
                buf += data
            if b0 & 0x80 and op is not None:
                return op, bytes(buf)

    def close(self):
        if not self.closed:
            self.closed = True
            try:
                self.writer.write(struct.pack("!BB", 0x80 | OP_CLOSE, 0))
            except Exception:
                pass


# ---------------------------------------------------------------------------
# Auth: a token in the URL once, then an HttpOnly cookie. The copilot port can type into
# Claude, so nothing gets in without it, and WebSockets must come from our own pages.
# ---------------------------------------------------------------------------
def load_token():
    path = os.path.join(mrx.BASE_DIR, "copilot.token")
    try:
        with open(path) as f:
            token = f.read().strip()
    except OSError:
        token = ""
    if not token:
        os.makedirs(mrx.BASE_DIR, mode=0o700, exist_ok=True)
        token = secrets.token_urlsafe(18)
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        os.write(fd, token.encode())
        os.close(fd)
    return token


def _cookies(req):
    out = {}
    for part in req.headers.get("cookie", "").split(";"):
        k, _, v = part.strip().partition("=")
        if k:
            out[k] = v
    return out


def authorize(req):
    """True if allowed; False if not; None if we already answered (token -> cookie redirect)."""
    if Config.token is None:
        return True
    given = req.query.get("token")
    if given is not None and secrets.compare_digest(given.encode(), Config.token.encode()):
        rest = urllib.parse.urlencode({k: v for k, v in req.query.items() if k != "token"})
        req.respond(302, headers={"Location": req.path + ("?" + rest if rest else ""),
                                  "Set-Cookie": f"{COOKIE}={Config.token}; Path=/; HttpOnly; SameSite=Lax; "
                                                "Max-Age=2592000"})
        return None
    return secrets.compare_digest(_cookies(req).get(COOKIE, "").encode(), Config.token.encode())


def same_origin(req):
    origin = req.headers.get("origin")
    return origin is None or urllib.parse.urlsplit(origin).netloc == req.headers.get("host")


UNAUTHORIZED = """<!doctype html><meta charset=utf-8><title>copilot</title>
<body style="font:15px system-ui;max-width:560px;margin:80px auto;color:#1f2328">
<h2>Not signed in</h2><p>Open the link that <code>minirex copilot</code> printed when it started:
it carries an access token, which this browser then keeps in a cookie.</p>
<p>Lost it? It's also in <code>~/.minirex/copilot.token</code>: append
<code>?token=…</code> to this address.</p>"""


# ---------------------------------------------------------------------------
# Routes
# ---------------------------------------------------------------------------
async def handle(reader, writer):
    try:
        try:
            head = await asyncio.wait_for(reader.readuntil(b"\r\n\r\n"), 30)
        except (asyncio.IncompleteReadError, asyncio.LimitOverrunError, asyncio.TimeoutError, ConnectionError):
            return
        lines = head.decode("latin-1").split("\r\n")
        try:
            method, target, _ = lines[0].split(" ", 2)
        except ValueError:
            return
        items = [(k.strip(), v.strip()) for k, _, v in (ln.partition(":") for ln in lines[1:] if ":" in ln)]
        req = Request(method, target, items, reader, writer)
        try:
            await route(req)
        except CopilotError as e:
            req.json({"error": str(e)}, 400)
    except (ConnectionError, asyncio.IncompleteReadError):
        pass
    except Exception as e:
        log(f"request failed: {e!r}")
    finally:
        try:
            await asyncio.wait_for(writer.drain(), 5)
        except Exception:
            pass
        writer.close()


async def route(req):
    p = req.path
    if p == "/favicon.ico":
        return req.respond(204)
    if p == "/icon.svg":                        # public, like a favicon: the sign-in page has none
        with open(ICON, "rb") as f:
            return req.respond(200, f.read(), "image/svg+xml")
    ok = authorize(req)
    if ok is None:
        return None
    if not ok:
        return req.respond(401, UNAUTHORIZED, "text/html; charset=utf-8")
    if p.startswith("/proxy/"):
        return await proxy(req)
    if p == "/ws/term":
        return await ws_term(req)
    if p == "/" or re.match(r"^/app/[a-z0-9_-]+/?$", p):
        with open(WEB_PAGE, "rb") as f:
            return req.respond(200, f.read(), "text/html; charset=utf-8")
    if p == "/api/apps" and req.method == "GET":
        live = await app_sessions(None)
        return req.json([await app_summary(a, live, limit=6) for a in load_apps().values()])
    m = re.match(r"^/api/apps/([a-z0-9_-]+)(/stop)?$", p)
    if m:
        app = load_apps().get(m.group(1))
        if not app:
            return req.json({"error": "no such app"}, 404)
        if not m.group(2) and req.method == "GET":
            return req.json(await app_summary(app, await app_sessions(app["name"])))
        if m.group(2) and req.method == "POST":
            conv = (json.loads(await req.body() or b"{}") or {}).get("conv")
            for s in await app_sessions(app["name"]):
                if s["meta"].get("role") == "agent" and s["meta"].get("conv") == conv:
                    await daemon_call({"op": "kill", "name": s["name"]})
                    return req.json({"ok": True})
            return req.json({"error": "that conversation isn't running"}, 404)
    return req.respond(404, "not found")


async def ws_term(req):
    """One browser terminal <-> one minirex attach. Binary frames carry raw PTY bytes both
    ways; text frames carry JSON control (hello/resize up; session/ports/exit/error down)."""
    if req.headers.get("upgrade", "").lower() != "websocket":
        return req.respond(400, "expected a WebSocket upgrade")
    if not same_origin(req):
        return req.respond(403, "cross-origin WebSocket refused")
    app = load_apps().get(req.query.get("app", ""))
    if not app:
        return req.respond(404, "no such app")
    ws = await WebSocket.accept(req)
    dw = None
    try:
        msg = await asyncio.wait_for(ws.recv(), 15)   # hello: the browser's terminal size
        if msg is None:
            return None
        hello = json.loads(msg[1])
        rows, cols = clamp(hello.get("rows"), 5, 500, 24), clamp(hello.get("cols"), 10, 1000, 80)
        await ensure_setup(app, lambda text: ws.send_json({"type": "status", "text": text}))
        name, conv = await ensure_agent(app, req.query.get("conv", ""), rows, cols)
        await ensure_services(app)
        dr, dw = await open_daemon()
        dw.write(mrx.jpack(mrx.T_REQ, {"op": "attach", "name": name, "rows": rows, "cols": cols}))
        _, data = await mrx.read_frame(dr)
        resp = json.loads(data)
        if not resp.get("ok"):
            raise CopilotError(resp.get("error") or "attach failed")
    except (CopilotError, OSError, ValueError, asyncio.TimeoutError, asyncio.IncompleteReadError) as e:
        ws.send_json({"type": "error", "error": str(e) or e.__class__.__name__})
        ws.close()
        if dw:
            dw.close()
        return None
    ws.send_json({"type": "session", "app": app["name"], "conv": conv, "session": name})

    def push_ports():
        ws.send_json({"type": "ports", "ports": FLEET.ports(app["name"])})

    FLEET.listen(app["name"], push_ports)
    push_ports()

    async def down():                           # daemon -> browser
        while True:
            t, data = await mrx.read_frame(dr)
            if t == mrx.T_OUT:
                ws.send(OP_BINARY, data)
                await req.writer.drain()
            elif t == mrx.T_EXIT:
                ws.send_json({"type": "exit", "status": json.loads(data).get("status")})
                return

    async def up():                             # browser -> daemon
        while True:
            msg = await ws.recv()
            if msg is None:
                return
            op, data = msg
            if op == OP_BINARY:
                dw.write(mrx.pack(mrx.T_IN, data))
            else:
                m = json.loads(data)
                if m.get("type") == "resize":
                    dw.write(mrx.jpack(mrx.T_RESIZE, {"rows": clamp(m.get("rows"), 5, 500, rows),
                                                      "cols": clamp(m.get("cols"), 10, 1000, cols)}))
            await dw.drain()

    tasks = [asyncio.ensure_future(down()), asyncio.ensure_future(up())]
    try:
        done, _ = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
        for t in done:
            if not t.cancelled() and t.exception() and not isinstance(
                    t.exception(), (ConnectionError, asyncio.IncompleteReadError)):
                log(f"terminal relay: {t.exception()!r}")
    finally:
        for t in tasks:
            t.cancel()
        FLEET.unlisten(app["name"], push_ports)
        try:
            dw.write(mrx.pack(mrx.T_DETACH))
            dw.close()
        except Exception:
            pass
        ws.close()
    return None


# ---------------------------------------------------------------------------
# /proxy/<port>/...: a byte splice to a port that one of copilot's sessions listens on.
# Only the request line and a few headers are touched; bodies, chunked encoding and
# WebSocket upgrades pass through untouched.
#
# The server sees a request as if the browser had come to it directly: Host is
# 127.0.0.1:<port>, and Origin (when the browser sends one) http://127.0.0.1:<port>. Local
# servers check those against DNS rebinding and cross-site requests (tkt, Vite, Jupyter...),
# and copilot's public name is never known in advance. Copilot does those checks itself
# first: a request needs its cookie, and one carrying a foreign Origin is refused. The
# original host goes along as X-Forwarded-Host, the path prefix as X-Forwarded-Prefix.
# ---------------------------------------------------------------------------
HOP_HEADERS = {"connection", "keep-alive", "proxy-connection", "te", "trailer", "upgrade"}
REPLACED_HEADERS = {"host", "origin", "x-forwarded-host", "x-forwarded-prefix"}


async def pipe(reader, writer):
    try:
        while True:
            data = await reader.read(65536)
            if not data:
                break
            writer.write(data)
            await writer.drain()
    except (ConnectionError, OSError):
        pass
    finally:
        try:
            if writer.can_write_eof():
                writer.write_eof()
        except (OSError, RuntimeError):
            pass


def _strip_our_cookie(value):
    keep = [c for c in value.split(";") if c.strip() and not c.strip().startswith(COOKIE + "=")]
    return ";".join(keep).strip()


def _rewrite_location(value, port):
    u = urllib.parse.urlsplit(value)
    if u.scheme and u.hostname in ("127.0.0.1", "localhost", "::1") and u.port == port:
        value = urllib.parse.urlunsplit(("", "", u.path or "/", u.query, u.fragment))
    if value.startswith("/") and not value.startswith("//"):
        return f"/proxy/{port}{value}"
    return value


def _response_head(head, port):
    """Location points back into /proxy/<port>/. A page that refuses to be framed at all
    (X-Frame-Options: DENY, CSP frame-ancestors 'none', as tkt's does) may still be framed by its
    own origin, which behind the proxy is copilot's: that is how the right pane shows it. Other
    sites still can't frame it."""
    lines = head.decode("latin-1").split("\r\n")
    switching = lines[0].split(" ")[1:2] == ["101"]
    out = [lines[0]]
    for line in lines[1:]:
        if not line:
            continue
        k, _, v = line.partition(":")
        kl, v = k.strip().lower(), v.strip()
        if not switching and kl in ("connection", "keep-alive"):
            continue
        if kl == "location":
            line = f"{k}: {_rewrite_location(v, port)}"
        elif kl == "x-frame-options" and v.lower() == "deny":
            line = f"{k}: SAMEORIGIN"
        elif kl == "content-security-policy":
            line = f"{k}: " + re.sub(r"(frame-ancestors\s+)'none'", r"\1'self'", v, flags=re.I)
        out.append(line)
    if not switching:
        out.append("Connection: close")
    return ("\r\n".join(out) + "\r\n\r\n").encode("latin-1")


async def proxy(req):
    m = re.match(r"^/proxy/(\d{1,5})(/.*)?$", req.path)
    if not m:
        return req.respond(404, "not found")
    port = int(m.group(1))
    query = "?" + req.rawquery if req.rawquery else ""
    if m.group(2) is None:                      # relative URLs need the trailing slash
        return req.respond(302, headers={"Location": f"/proxy/{port}/{query}"})
    target = FLEET.target(port)
    if not target:
        return req.respond(404, f"port {port} isn't served by any copilot app session")
    if not same_origin(req):
        return req.respond(403, "cross-origin request refused")
    upgrade = "upgrade" in req.headers.get("connection", "").lower() and "upgrade" in req.headers
    host = f"[{target['host']}]:{port}" if ":" in target["host"] else f"{target['host']}:{port}"
    lines = [f"{req.method} {m.group(2)}{query} HTTP/1.1", f"Host: {host}"]
    for k, v in req.header_items:
        kl = k.lower()
        if kl in HOP_HEADERS or kl in REPLACED_HEADERS:
            continue
        if kl == "cookie":
            v = _strip_our_cookie(v)            # the app never sees copilot's token
            if not v:
                continue
        lines.append(f"{k}: {v}")
    if "origin" in req.headers:
        lines.append(f"Origin: http://{host}")
    lines += [f"Upgrade: {req.headers['upgrade']}", "Connection: Upgrade"] if upgrade else ["Connection: close"]
    if "host" in req.headers:
        lines.append(f"X-Forwarded-Host: {req.headers['host']}")
    lines.append(f"X-Forwarded-Prefix: /proxy/{port}")
    try:
        ur, uw = await asyncio.wait_for(asyncio.open_connection(target["host"], port), 5)
    except (OSError, asyncio.TimeoutError):
        return req.respond(502, f"nothing answering on port {port}")
    uw.write(("\r\n".join(lines) + "\r\n\r\n").encode("latin-1"))
    upstream = asyncio.ensure_future(pipe(req.reader, uw))   # request body, or WebSocket frames
    try:
        try:
            head = await asyncio.wait_for(ur.readuntil(b"\r\n\r\n"), 120)
        except (asyncio.IncompleteReadError, asyncio.LimitOverrunError, asyncio.TimeoutError, ConnectionError):
            return req.respond(502, f"bad response from port {port}")
        req.writer.write(_response_head(head, port))
        await pipe(ur, req.writer)
    finally:
        upstream.cancel()
        uw.close()
    return None


# ---------------------------------------------------------------------------
def main(argv=None):
    ap = argparse.ArgumentParser(prog="minirex copilot", description="minirex copilot: Claude on the left, "
                                 "the artifact it is building on the right.")
    ap.add_argument("--bind", default="127.0.0.1", help="address to listen on (default: 127.0.0.1)")
    ap.add_argument("--port", type=int, default=7777)
    ap.add_argument("--apps", action="append", metavar="DIR",
                    help="an app directory, or a directory of apps; repeatable. Replaces the list kept by "
                         "`minirex app` for this run")
    ap.add_argument("--agent", help="run this instead of each app's agent (default: claude); for testing")
    ap.add_argument("--no-auth", action="store_true",
                    help="no access token; only if nothing else on the network can reach the port")
    args = ap.parse_args(argv)
    Config.apps = [os.path.realpath(p) for p in args.apps] if args.apps else None
    Config.agent = shlex.split(args.agent) if args.agent else None
    Config.token = None if args.no_auth else load_token()

    async def serve():
        loop = asyncio.get_running_loop()
        await loop.run_in_executor(None, mrx.ensure_daemon)
        ping = await daemon_call({"op": "ping"})
        version = tuple(int(x) for x in re.findall(r"\d+", str(ping.get("version")))[:2])
        if version < DAEMON_MIN_VERSION:
            sys.exit(f"copilot: the running minirex daemon (pid {ping.get('pid')}) is version {ping.get('version')}; "
                     f"copilot needs {'.'.join(map(str, DAEMON_MIN_VERSION))} or newer.\n"
                     f"  Its sessions end when it stops. Check them with `minirex ls`, then:\n"
                     f"  minirex daemon --restart --force")
        fleet = loop.create_task(FLEET.run())
        try:
            server = await asyncio.start_server(handle, args.bind, args.port, limit=64 * 1024)
        except OSError as e:
            sys.exit(f"copilot: cannot listen on {args.bind}:{args.port}: {e.strerror}")
        host = "127.0.0.1" if args.bind in ("", "0.0.0.0", "::") else args.bind
        host = f"[{host}]" if ":" in host else host
        apps, problems = registry.load_apps(registry.sources(Config.apps))
        where = "--apps" if Config.apps else (registry.CONFIG if registry.read_config() is not None
                                             else "the example apps (no config yet)")
        print(f"copilot: {len(apps)} apps from {where}: {', '.join(apps) or 'none; add one with `minirex app add PATH`'}",
              flush=True)
        for p in problems:
            print(f"copilot: ! {p}", flush=True)
        print(f"copilot: open http://{host}:{args.port}/" + (f"?token={Config.token}" if Config.token else ""),
              flush=True)
        async with server:
            await server.serve_forever()
        fleet.cancel()

    try:
        asyncio.run(serve())
    except KeyboardInterrupt:
        pass


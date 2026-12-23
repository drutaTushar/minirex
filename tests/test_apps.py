"""Tests for the example apps' plumbing. Run: python3 tests/test_apps.py

1. preview_server.py: the files/, kit/ and fallback routes, path safety, richer status reports.
2. Through copilot, with a fake Claude:
   - first-run `setup` from app.json runs once, with progress in the terminal;
   - landing (Vite): a dev server the agent starts is discovered, served under /proxy/<port>/
     (page, modules, HMR WebSocket), and compile errors land in .preview/status.json;
   - picker (MCP): the agent launches the app's MCP server from .mcp.json like Claude Code
     does; picks made over the page's WebSocket (through copilot's proxy) come back from the
     get_picked_items tool, and a tool call pushes a change to the page.
   - plugins and channels: app.json "plugins"/"channels" become Claude's --plugin-dir and
     --dangerously-load-development-channels flags; bad entries are reported, not started.
   - review (a plugin whose MCP server is a channel): a comment posted in the page (through
     copilot's proxy) reaches the agent as a channel event; the reply tool, edits to the doc
     and show_doc reach the page over its event stream; foreign origins are refused.

The Vite parts need `npm install` in apps/landing and apps/picker, the review app
`npm install --prefix plugin` in apps/review; they are skipped otherwise.
Everything runs on copies of the apps in a temp dir, with an isolated minirex daemon."""
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import test_copilot as tc  # noqa: E402  (its harness: temp dirs, isolated daemon, HTTP + WebSocket clients)

ROOT, TMP, check = tc.ROOT, tc.TMP, tc.check
REAL_APPS = os.path.join(ROOT, "apps")
APPS = os.path.join(TMP, "repo", "apps")      # mirrors the checkout: the Vite apps import ../../minirex/

# A fake Claude. Like Claude Code, it starts the MCP servers in .mcp.json and in each
# `--plugin-dir` plugin's .mcp.json (${CLAUDE_PLUGIN_ROOT} expanded), as its own children. A
# plugin server that declares the claude/channel capability is registered as a channel only
# when `--dangerously-load-development-channels` names it (plugin:<name>@inline); its channel
# events are printed as `CHANNEL <json>`. Then it obeys lines typed into its terminal: `dev`
# runs `npm run dev` the way Claude would, `call <tool> <json>` calls an MCP tool and prints
# `RESULT <json>`.
AGENT_PY = os.path.join(TMP, "fake_claude.py")
with open(AGENT_PY, "w") as _f:
    _f.write(r'''import itertools, json, os, queue, subprocess, sys, threading
argv, ids = sys.argv[1:], itertools.count(1)
print("argv " + json.dumps(argv), flush=True)
dev_channels = []
for i, a in enumerate(argv):
    if a == "--dangerously-load-development-channels":
        for b in argv[i + 1:]:
            if b.startswith("--"):
                break
            dev_channels.append(b)
specs = []                                       # (label, spec, plugin root or None, channel allowed)
if os.path.exists(".mcp.json"):
    for name, spec in json.load(open(".mcp.json"))["mcpServers"].items():
        specs.append((name, spec, None, f"server:{name}" in dev_channels))
for i, a in enumerate(argv):
    if a == "--plugin-dir":
        root = argv[i + 1]
        plugin = json.load(open(os.path.join(root, ".claude-plugin", "plugin.json")))["name"]
        if os.path.exists(os.path.join(root, ".mcp.json")):
            for name, spec in json.load(open(os.path.join(root, ".mcp.json")))["mcpServers"].items():
                specs.append((f"plugin:{plugin}:{name}", spec, root, f"plugin:{plugin}@inline" in dev_channels))
servers = []
def reader(srv):
    for line in srv["p"].stdout:
        m = json.loads(line)
        if m.get("method") == "notifications/claude/channel":
            if srv["channel"]:                   # Claude Code drops events from servers it didn't register
                print("CHANNEL " + json.dumps({"source": srv["label"], **m["params"]}), flush=True)
        elif "id" in m:
            srv["replies"].put(m)
for label, spec, root, allowed in specs:
    sub = (lambda v: v.replace("${CLAUDE_PLUGIN_ROOT}", root)) if root else (lambda v: v)
    env = dict(os.environ, CLAUDE_PROJECT_DIR=os.getcwd(), **({"CLAUDE_PLUGIN_ROOT": root} if root else {}))
    p = subprocess.Popen([sub(spec["command"]), *map(sub, spec.get("args", []))], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env)
    srv = {"label": label, "p": p, "replies": queue.Queue(), "tools": [], "channel": False, "allowed": allowed}
    threading.Thread(target=reader, args=(srv,), daemon=True).start()
    servers.append(srv)
def rpc(srv, method, params=None, notify=False):
    msg = {"jsonrpc": "2.0", "method": method, **({"params": params} if params is not None else {})}
    if not notify:
        msg["id"] = next(ids)
    srv["p"].stdin.write((json.dumps(msg) + "\n").encode()); srv["p"].stdin.flush()
    while not notify:
        r = srv["replies"].get(timeout=20)
        if r.get("id") == msg["id"]:
            return r
for srv in servers:
    caps = rpc(srv, "initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "fake-claude", "version": "0"}})["result"]["capabilities"]
    rpc(srv, "notifications/initialized", {}, notify=True)
    srv["tools"] = [t["name"] for t in rpc(srv, "tools/list", {})["result"]["tools"]]
    srv["channel"] = srv["allowed"] and "claude/channel" in (caps.get("experimental") or {})
    if srv["channel"]:
        print("channel-registered " + srv["label"], flush=True)
if servers:
    print("tools:", ",".join(t for srv in servers for t in srv["tools"]), flush=True)
print("agent-ready", flush=True)
for line in sys.stdin:
    cmd = line.strip()
    if cmd == "dev":
        subprocess.Popen(["npm", "run", "dev"], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        print("dev-started", flush=True)
    elif cmd.startswith("call "):
        _, tool, args = cmd.split(" ", 2)
        srv = next((x for x in servers if tool in x["tools"]), None)
        res = rpc(srv, "tools/call", {"name": tool, "arguments": json.loads(args)}).get("result") if srv else {"error": "no such tool"}
        print("RESULT " + json.dumps(res), flush=True)
''')
AGENT = f"{sys.executable} -u {AGENT_PY}"


def has_node_modules(app):
    return os.path.isdir(os.path.join(REAL_APPS, app, "node_modules"))


def copy_app(name, modules=("",)):
    """A private copy of apps/<name>, sharing node_modules (symlinks) with the real one: in the
    app directory, and in each of `modules` (e.g. a plugin folder)."""
    src, dst = os.path.join(REAL_APPS, name), os.path.join(APPS, name)
    shutil.copytree(src, dst, ignore=shutil.ignore_patterns("node_modules", ".preview", ".review", "dist"))
    for sub in modules:
        if os.path.isdir(os.path.join(src, sub, "node_modules")):
            os.symlink(os.path.join(src, sub, "node_modules"), os.path.join(dst, sub, "node_modules"))
    return dst


# --------------------------------------------------------------------------- preview_server
def test_preview_server():
    d = os.path.join(TMP, "pv")
    for sub in ("viewer", "decks/assets"):
        os.makedirs(os.path.join(d, sub))
    with open(os.path.join(d, "app.json"), "w") as f:
        json.dump({"artifacts": {"dir": "decks", "ext": [".md"]}}, f)
    for path, text in (("viewer/index.html", "<h1>viewer</h1>"), ("decks/a.md", "# A"), ("decks/assets/x.svg", "<svg/>"),
                       ("decks/.secret", "no"), ("secret.txt", "no")):
        with open(os.path.join(d, path), "w") as f:
            f.write(text)
    p = subprocess.Popen([sys.executable, tc.MINIREX, "preview"], cwd=d, env=dict(tc.ENV, PORT="0"), stdout=subprocess.PIPE,
                         stderr=subprocess.DEVNULL, text=True)
    try:
        port = int(re.search(r"127\.0\.0\.1:(\d+)", p.stdout.readline()).group(1))

        def get(path):
            c = __import__("http.client").client.HTTPConnection("127.0.0.1", port, timeout=5)
            c.request("GET", path)
            r = c.getresponse()
            return r.status, r.getheader("Content-Type", ""), r.read()

        st, ct, body = get("/files/a.md")
        check("preview: files/ serves an artifact", st == 200 and body == b"# A", (st, body))
        st, ct, _ = get("/assets/x.svg")
        check("preview: a relative path in an artifact falls back to the artifacts dir", st == 200 and "svg" in ct, (st, ct))
        st, ct, _ = get("/kit/kit.js")
        check("preview: kit/ serves the shared viewer kit", st == 200 and "javascript" in ct, (st, ct))
        bad = ["/files/../app.json", "/files/%2e%2e/app.json", "/files/.secret", "/secret.txt", "/kit/../preview_server.py"]
        codes = {b: get(b)[0] for b in bad}
        check("preview: no dot-files, nothing outside the artifacts dir", all(c == 404 for c in codes.values()), codes)

        c = __import__("http.client").client.HTTPConnection("127.0.0.1", port, timeout=5)
        c.request("POST", "/api/status", body=json.dumps({"file": "a.md", "ok": True, "warnings": ["slide 2 overflows"],
                                                           "info": {"slide": 3, "ok": "not-overridden"}}))
        c.getresponse().read()
        with open(os.path.join(d, ".preview", "status.json")) as f:
            entry = json.load(f)["a.md"]
        check("preview: status keeps warnings and info, info can't override ok/error",
              entry["ok"] is True and entry["warnings"] == ["slide 2 overflows"] and entry["slide"] == 3, entry)
    finally:
        p.terminate()


# ------------------------------------------------------------------------------ via copilot
class HMRClient(tc.WSClient):
    """Vite's HMR WebSocket, the way the page's /@vite/client opens it."""

    def __init__(self, path, cookie, origin):
        self.s = socket.create_connection(("127.0.0.1", tc.PORT), timeout=10)
        lines = [f"GET {path} HTTP/1.1", f"Host: 127.0.0.1:{tc.PORT}", "Upgrade: websocket", "Connection: Upgrade",
                 "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version: 13",
                 "Sec-WebSocket-Protocol: vite-hmr", f"Cookie: {cookie}", f"Origin: {origin}"]
        self.s.sendall(("\r\n".join(lines) + "\r\n\r\n").encode())
        self.buf = b""
        while b"\r\n\r\n" not in self.buf:
            chunk = self.s.recv(4096)
            if not chunk:
                break
            self.buf += chunk
        head, _, self.buf = self.buf.partition(b"\r\n\r\n")
        self.status = int(head.split()[1]) if head else 0

    def events(self, until, timeout=10):
        msgs, end = [], time.time() + timeout
        while time.time() < end:
            try:
                op, data = self.recv(max(0.05, end - time.time()))
            except (socket.timeout, EOFError):
                break
            if op == 1:
                msgs.append(json.loads(data))
                if until(msgs):
                    return msgs, True
        return msgs, False


class SSEClient:
    """An EventSource, through copilot's proxy: `data: <json>` events from a GET that stays open."""

    def __init__(self, path, cookie):
        self.s = socket.create_connection(("127.0.0.1", tc.PORT), timeout=10)
        self.s.sendall((f"GET {path} HTTP/1.1\r\nHost: 127.0.0.1:{tc.PORT}\r\nCookie: {cookie}\r\n"
                        "Accept: text/event-stream\r\n\r\n").encode())
        self.buf = b""
        while b"\r\n\r\n" not in self.buf:
            chunk = self.s.recv(4096)
            if not chunk:
                break
            self.buf += chunk
        head, _, self.buf = self.buf.partition(b"\r\n\r\n")
        self.status = int(head.split()[1]) if head else 0
        self.type = next((ln.split(b":", 1)[1].strip().decode() for ln in head.split(b"\r\n")
                          if ln.lower().startswith(b"content-type:")), "")

    def events(self, until, timeout=10):
        msgs, end = [], time.time() + timeout
        while True:
            while (m := re.search(rb"data: (.*?)\n\n", self.buf)):        # each event is one chunk: no framing inside
                self.buf = self.buf[m.end():]
                msgs.append(json.loads(m.group(1)))
                if until(msgs):
                    return msgs, True
            if time.time() >= end:
                return msgs, False
            self.s.settimeout(max(0.05, end - time.time()))
            try:
                chunk = self.s.recv(65536)
            except socket.timeout:
                return msgs, False
            if not chunk:
                return msgs, False
            self.buf += chunk

    def close(self):
        self.s.close()


def open_app(name, cookie):
    w = tc.WSClient(f"/ws/term?app={name}&conv=new", cookie, origin=f"http://127.0.0.1:{tc.PORT}")
    w.send_json({"type": "hello", "rows": 30, "cols": 200})
    return w


def agent_port(msgs):
    latest = next((x["ports"] for x in reversed(msgs) if x["type"] == "ports"), [])
    return next((p["port"] for p in latest if p["role"] == "agent"), None)


def wait_agent_port(w, msgs, timeout=20):
    if agent_port(msgs) is None:
        msgs = msgs + w.collect(lambda o, m: agent_port(m) is not None, timeout=timeout)[1]
    return agent_port(msgs)


def hmr(port, cookie):
    st, _, client = tc.http_req("GET", f"/proxy/{port}/@vite/client", cookie)
    m = re.search(rb'const wsToken = "([^"]+)"', client)
    return HMRClient(f"/proxy/{port}/?token={m.group(1).decode() if m else ''}", cookie, f"http://127.0.0.1:{tc.PORT}")


def call(w, tool, args):
    w.send(2, f"call {tool} {json.dumps(args)}\r".encode())
    out, _, ok = w.collect(lambda o, m: re.search(rb"\nRESULT (.*?)\r\n", o) is not None, timeout=10)
    m = re.search(rb"\nRESULT (.*?)\r\n", out)
    return json.loads(m.group(1)) if m else {"error": out[-500:]}


def test_setup(cookie):
    w = open_app("setupdemo", cookie)
    out, msgs, ok = w.collect(lambda o, m: b"agent-ready" in o)
    status = [x["text"] for x in msgs if x["type"] == "status"]
    check("setup: runs before the agent, with progress pushed to the browser",
          ok and status and "First run" in status[0] and os.path.exists(os.path.join(APPS, "setupdemo", "marker")), (status, msgs))
    w.close()
    w = open_app("setupdemo", cookie)
    _, msgs, ok = w.collect(lambda o, m: b"agent-ready" in o)
    check("setup: skipped once its marker exists", ok and not any(x["type"] == "status" for x in msgs), msgs)
    w.close()
    w = open_app("setupfail", cookie)
    _, msgs, ok = w.collect(lambda o, m: any(x["type"] == "error" for x in m))
    check("setup: a failing setup is reported and Claude isn't started",
          ok and "setup failed" in msgs[-1]["error"] and "boom" in msgs[-1]["error"], msgs)
    w.close()


def test_landing(cookie):
    app = os.path.join(APPS, "landing")
    w = open_app("landing", cookie)
    _, msgs, ok = w.collect(lambda o, m: b"agent-ready" in o)
    w.send(2, b"dev\r")
    port = wait_agent_port(w, msgs)
    check("landing: the dev server the agent starts is discovered", port is not None, msgs)
    if not port:
        return w
    st, _, page = tc.http_req("GET", f"/proxy/{port}/", cookie)
    check("landing: page served under /proxy/<port>/ with prefixed asset URLs",
          st == 200 and f'src="/proxy/{port}/@vite/client"'.encode() in page and f"/proxy/{port}/src/main.js".encode() in page,
          (st, page[:400]))
    st, hdrs, js = tc.http_req("GET", f"/proxy/{port}/src/main.js", cookie)
    check("landing: modules load through the proxy", st == 200 and "javascript" in hdrs.get("content-type", "") and b"style.css" in js, st)
    h = hmr(port, cookie)
    msgs, ok = h.events(lambda m: any(x.get("type") == "connected" for x in m))
    check("landing: Vite's HMR WebSocket connects through copilot's proxy", h.status == 101 and ok, (h.status, msgs))
    h.close()

    status_file = os.path.join(app, ".preview", "status.json")
    main_js = os.path.join(app, "src", "main.js")
    good = open(main_js).read()
    with open(main_js, "a") as f:
        f.write("\nconst broken = (;\n")

    def status():
        try:
            with open(status_file) as f:
                return json.load(f).get("src/main.js", {})
        except (OSError, ValueError):
            return {}
    end = time.time() + 10
    while time.time() < end and status().get("ok") is not False:
        time.sleep(0.2)
    s = status()
    check("landing: a compile error lands in .preview/status.json, no browser needed",
          s.get("ok") is False and "main.js" in (s.get("error") or ""), s)
    with open(main_js, "w") as f:
        f.write(good)
    end = time.time() + 10
    while time.time() < end and status().get("ok") is not True:
        time.sleep(0.2)
    check("landing: fixing it flips the status back to ok", status().get("ok") is True, status())
    with open(os.path.join(app, ".preview", "server.json")) as f:
        info = json.load(f)
    check("landing: .preview/server.json says where the dev server runs", info.get("port") == port, info)
    return w


def test_picker(cookie):
    w = open_app("picker", cookie)
    out, msgs, ok = w.collect(lambda o, m: b"agent-ready" in o, timeout=20)
    check("picker: the agent starts the app's MCP server from .mcp.json and sees its tools",
          ok and b"get_picked_items" in out and b"show_message" in out, out[-600:])
    port = wait_agent_port(w, msgs)
    check("picker: the MCP server's page (a child of the agent) is discovered", port is not None, msgs)
    if not port:
        return w
    st, _, page = tc.http_req("GET", f"/proxy/{port}/", cookie)
    check("picker: page served through the proxy", st == 200 and b"get_picked_items" in page, st)

    h = hmr(port, cookie)
    h.send_json({"type": "custom", "event": "picker:hello", "data": {}})
    msgs, ok = h.events(lambda m: any(x.get("event") == "picker:state" for x in m))
    board = next((x["data"] for x in msgs if x.get("event") == "picker:state"), {})
    check("picker: the page gets the board over the HMR WebSocket", ok and len(board.get("items", [])) > 5, msgs)
    for item in ("garlic", "pasta", "chili"):
        h.send_json({"type": "custom", "event": "picker:toggle", "data": {"id": item}})
    h.events(lambda m: sum(x.get("event") == "picker:state" for x in m) >= 3, timeout=5)

    res = call(w, "get_picked_items", {})
    picked = json.loads(res["content"][0]["text"])["picked"] if "content" in res else res
    check("picker: picks made in the page come back from the get_picked_items MCP tool",
          [p["label"] for p in picked] == ["Garlic", "Pasta", "Chili flakes"] if isinstance(picked, list) else False, res)

    call(w, "show_message", {"title": "Aglio e olio", "body": "1. Boil the **pasta**"})
    msgs, ok = h.events(lambda m: any((x.get("data") or {}).get("message", {}) and x["data"]["message"]["title"] == "Aglio e olio" for x in m))
    check("picker: an MCP tool call pushes a change to the page", ok, msgs)
    res = call(w, "set_picks", {"ids": ["nope"]})
    check("picker: bad ids come back as a tool error Claude can read", res.get("isError") is True, res)
    h.close()
    return w


def agent_args(out):
    m = re.search(rb"argv (\[.*?\])\r\n", out)
    return json.loads(m.group(1)) if m else None


def channel_events(out):
    return [json.loads(m) for m in re.findall(rb"(?:^|\n)CHANNEL (.*?)\r\n", bytes(out))]


def make_plugin_apps():
    """Small apps for copilot's handling of "plugins" and "channels"; `p` is a plugin named `tiny`."""
    def app(name, conf, plugin=True):
        d = os.path.join(APPS, name)
        os.makedirs(os.path.join(d, "p", ".claude-plugin") if plugin else d)
        if plugin:
            with open(os.path.join(d, "p", ".claude-plugin", "plugin.json"), "w") as f:
                json.dump({"name": "tiny"}, f)
        with open(os.path.join(d, "app.json"), "w") as f:
            json.dump({"title": name, **conf}, f)
    app("plugonly", {"plugins": ["p"]})
    app("plugchan", {"plugins": ["p"], "channels": ["tiny"]})
    app("plugmissing", {"plugins": ["nope"]}, plugin=False)
    app("plugwrongchan", {"plugins": ["p"], "channels": ["other"]})
    app("plugotheragent", {"agent": ["codex"], "plugins": ["p"]})


def test_plugin_config(cookie):
    for name, want_plugin, want_channel in (("plugonly", True, False), ("plugchan", True, True)):
        w = open_app(name, cookie)
        out, _, ok = w.collect(lambda o, m: b"agent-ready" in o)
        args = agent_args(out) or []
        folder = os.path.realpath(os.path.join(APPS, name, "p"))
        has_plugin = args[:2] == ["--plugin-dir", folder]
        has_channel = "--dangerously-load-development-channels" in args and \
            args[args.index("--dangerously-load-development-channels") + 1] == "plugin:tiny@inline"
        check(f"plugins: {name} starts Claude with --plugin-dir <abs folder>"
              + (" and the development channel flag" if want_channel else ", no channel flag"),
              ok and has_plugin == want_plugin and has_channel == want_channel and "--session-id" in args, args)
        w.close()
    for name, want in (("plugmissing", "has no readable .claude-plugin/plugin.json"),
                       ("plugwrongchan", "channel 'other' isn't one of the app's plugins (tiny)"),
                       ("plugotheragent", "need the claude agent, not 'codex'")):
        w = open_app(name, cookie)
        _, msgs, ok = w.collect(lambda o, m: any(x["type"] in ("error", "session") for x in m))
        err = next((x["error"] for x in msgs if x["type"] == "error"), "")
        check(f"plugins: {name} is refused with a clear error, nothing started", ok and want in err, msgs)
        w.close()


def test_review(cookie):
    app = os.path.join(APPS, "review")
    w = open_app("review", cookie)
    out, msgs, ok = w.collect(lambda o, m: b"agent-ready" in o, timeout=20)
    args = agent_args(out) or []
    check("review: copilot loads the app's plugin and names it as a development channel",
          ok and ["--plugin-dir", os.path.join(app, "plugin")] == args[:2]
          and args[2:4] == ["--dangerously-load-development-channels", "plugin:review@inline"], args)
    check("review: the plugin's MCP server registers as a channel, with its tools",
          b"channel-registered plugin:review:review" in out and all(t in out for t in (b"reply", b"list_comments", b"show_doc")),
          out[-600:])
    port = wait_agent_port(w, msgs)
    check("review: the plugin server's page (a child of the agent) is discovered", port is not None, msgs)
    if not port:
        return w
    st, hdrs, page = tc.http_req("GET", f"/proxy/{port}/", cookie)
    check("review: page served through the proxy, with a strict CSP",
          st == 200 and b"review.js" in page and "script-src 'self'" in hdrs.get("content-security-policy", ""), (st, hdrs))
    st, _, doc = tc.http_req("GET", f"/proxy/{port}/api/doc?name=sample.md", cookie)
    doc = json.loads(doc) if st == 200 else {}
    check("review: the doc renders with source lines on its blocks, and no raw HTML",
          '<p data-l="5-8">' in doc.get("html", "") and doc.get("path") == "docs/sample.md", (st, doc.get("html", "")[:300]))

    ev = SSEClient(f"/proxy/{port}/api/events", cookie)
    check("review: the page's event stream works through the proxy", ev.status == 200 and ev.type.startswith("text/event-stream"),
          (ev.status, ev.type))
    own = {"Content-Type": "application/json", "Origin": f"http://127.0.0.1:{tc.PORT}"}
    comment = {"file": "sample.md", "lines": "5-8", "quote": "At the present point in time", "text": "Too wordy: one sentence."}
    st, _, body = tc.http_req("POST", f"/proxy/{port}/api/comment", cookie, json.dumps(comment), own)
    cid = json.loads(body).get("comment", {}).get("id") if st == 200 else None
    out, _, ok = w.collect(lambda o, m: len(channel_events(o)) >= 1)
    events = channel_events(out)
    e = events[0] if events else {}
    check("review: a comment posted in the page reaches Claude as a channel event",
          ok and cid and e.get("source") == "plugin:review:review"
          and e.get("meta") == {"kind": "comment", "comment_id": cid, "file": "docs/sample.md", "lines": "5-8"}
          and e.get("content") == "> At the present point in time\n\nToo wordy: one sentence.", (st, body, events))

    c = __import__("http.client").client.HTTPConnection("127.0.0.1", port, timeout=5)
    c.request("POST", "/api/comment", body=json.dumps(comment), headers={"Content-Type": "application/json", "Origin": "http://evil.example"})
    foreign = c.getresponse().status
    c = __import__("http.client").client.HTTPConnection("127.0.0.1", port, timeout=5)
    c.request("GET", "/api/state", headers={"Host": f"evil.example:{port}"})
    rebound = c.getresponse().status
    st_plain, _, _ = tc.http_req("POST", f"/proxy/{port}/api/comment", cookie, json.dumps(comment), {"Origin": f"http://127.0.0.1:{tc.PORT}"})
    check("review: the server refuses another site's page, DNS rebinding, and non-JSON posts",
          foreign == 403 and rebound == 403 and st_plain == 400, (foreign, rebound, st_plain))

    res = call(w, "reply", {"comment_id": cid, "text": "Cut it to one sentence."})
    msgs, ok = ev.events(lambda m: any(x["type"] == "comments" and any(
        t["id"] == cid and t["messages"][-1]["from"] == "claude" and not t["waiting"] for t in x["comments"]) for x in m))
    check("review: Claude's reply tool shows up in the page's thread", ok and "sent" in json.dumps(res), (res, msgs[-1:]))

    st, _, _ = tc.http_req("POST", f"/proxy/{port}/api/reply", cookie, json.dumps({"comment_id": cid, "text": "Shorter still?"}), own)
    out, _, ok = w.collect(lambda o, m: len(channel_events(o)) >= 1, timeout=10)
    events = channel_events(out)
    check("review: answering in the thread is another event, same comment_id",
          st == 200 and ok and events[-1]["meta"]["kind"] == "reply" and events[-1]["meta"]["comment_id"] == cid
          and events[-1]["content"] == "Shorter still?", (st, events))

    with open(os.path.join(app, "docs", "sample.md"), "a") as f:
        f.write("\nOne more line.\n")
    msgs, ok = ev.events(lambda m: any(x["type"] == "docs" for x in m))
    check("review: an edit to a doc is pushed to the page", ok, msgs)
    res = call(w, "show_doc", {"file": "docs/sample.md", "lines": "12-17"})
    msgs, ok = ev.events(lambda m: any(x["type"] == "show" for x in m))
    check("review: show_doc tells the page what to open", ok and msgs[-1] == {"type": "show", "name": "sample.md", "lines": "12-17"}, (res, msgs))
    res = call(w, "list_comments", {})
    threads = json.loads(res["content"][0]["text"]) if "content" in res else []
    check("review: list_comments returns the open threads with their messages",
          [t["id"] for t in threads] == [cid] and len(threads[0]["messages"]) == 3, res)
    res = call(w, "reply", {"comment_id": "c999", "text": "x"})
    check("review: an unknown comment_id is a tool error Claude can read", res.get("isError") is True, res)
    with open(os.path.join(app, ".review", "comments.json")) as f:
        saved = json.load(f)
    check("review: threads are saved in .review/comments.json", saved["comments"][0]["id"] == cid, saved)
    ev.close()
    return w


def main():
    test_preview_server()
    vite_ok = has_node_modules("landing") and has_node_modules("picker")
    os.makedirs(APPS)
    os.makedirs(os.path.join(TMP, "repo", "minirex"))
    shutil.copy(os.path.join(ROOT, "minirex", "vite-copilot.mjs"), os.path.join(TMP, "repo", "minirex"))
    for name, setup in (("setupdemo", [sys.executable, "-c", "import time; time.sleep(0.5); open('marker', 'w')"]),
                        ("setupfail", [sys.executable, "-c", "import sys; print('boom'); sys.exit(3)"])):
        os.makedirs(os.path.join(APPS, name))
        with open(os.path.join(APPS, name, "app.json"), "w") as f:
            json.dump({"title": name, "setup": {"unless": "marker", "run": setup}}, f)
    if vite_ok:
        copy_app("landing")
        copy_app("picker")
    else:
        print("SKIP Vite app tests: run `npm install` in apps/landing and apps/picker first")
    make_plugin_apps()
    review_ok = has_node_modules("review/plugin")
    if review_ok:
        copy_app("review", modules=("plugin",))
    else:
        print("SKIP review tests: run `npm install --prefix plugin` in apps/review first")

    tc.PORT = tc.free_port()
    env = dict(tc.ENV, PICKER_STATE=os.path.join(TMP, "picker.json"))
    cp = subprocess.Popen([*tc.COPILOT, "--port", str(tc.PORT), "--apps", APPS, "--agent", AGENT],
                          env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    token, banner, end = None, "", time.time() + 15
    while time.time() < end and token is None:
        line = cp.stdout.readline()
        banner += line
        m = re.search(r"token=(\S+)", line)
        token = m.group(1) if m else None
    keep = []
    try:
        st, hdrs, _ = tc.http_req("GET", f"/?token={token}")
        cookie = hdrs.get("set-cookie", "").split(";")[0]
        test_setup(cookie)
        test_plugin_config(cookie)
        if review_ok:
            keep.append(test_review(cookie))
        if vite_ok:
            keep.append(test_landing(cookie))
            keep.append(test_picker(cookie))
    finally:
        for w in keep:
            if w:
                w.close()
        cp.terminate()
        try:
            out, _ = cp.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            cp.kill()
            out = ""
        tc.stop_daemon()
        if not all(tc.passed):
            print("--- copilot output ---\n" + banner + (out or ""))


if __name__ == "__main__":
    main()
    print(f"\n{sum(tc.passed)}/{len(tc.passed)} passed")
    ok = bool(tc.passed) and all(tc.passed)
    if ok:                          # keep the temp dir (daemon log, app copies) only when something failed
        shutil.rmtree(TMP, ignore_errors=True)
    sys.exit(0 if ok else 1)

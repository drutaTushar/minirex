"""End-to-end tests for minirex copilot. Run: python3 tests/test_copilot.py

Uses a fake agent (bash + cat) instead of Claude, an isolated minirex daemon and a
temporary CLAUDE_CONFIG_DIR, so it never touches your real sessions or conversations."""
import base64
import http.client
import json
import os
import re
import shlex
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time
import uuid

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
MINIREX = os.path.join(ROOT, "minirex", "__main__.py")     # the checkout's minirex, not an installed one
# MINIREX_CMD runs another build instead, e.g. MINIREX_CMD=/path/to/go-built/minirex
MINIREX_CMD = shlex.split(os.environ["MINIREX_CMD"]) if os.environ.get("MINIREX_CMD") else [sys.executable, MINIREX]
COPILOT = [*MINIREX_CMD, "copilot"]

TMP = os.path.realpath(tempfile.mkdtemp(prefix="mrx-cp-"))
CLAUDE_DIR = os.path.join(TMP, "claude")
APPS = os.path.join(TMP, "apps")
# CLAUDECODE=1 mimics starting copilot from inside a Claude Code session: the daemon inherits
# it, and copilot must strip it so the Claude it launches doesn't think it is nested.
ENV = dict(os.environ, MINIREX_DIR=os.path.join(TMP, "mrx"), CLAUDE_CONFIG_DIR=CLAUDE_DIR, HOME=TMP, CLAUDECODE="1")
# The fake agent behaves like Claude Code where it matters: it listens on a port of its own
# (internal; must stay hidden) and starts a server as a child process (must be exposed).
AGENT_PY = os.path.join(TMP, "fake_agent.py")
with open(AGENT_PY, "w") as _f:
    _f.write("""import os, socket, subprocess, sys
own = socket.socket(); own.bind(("127.0.0.1", 0)); own.listen()
print("agent-args:", " ".join(sys.argv[1:]))
print("nested=" + os.environ.get("CLAUDECODE", "no"))
print("own-port", own.getsockname()[1], flush=True)
subprocess.Popen([sys.executable, "-m", "http.server", "0", "--bind", "127.0.0.1"],
                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
for line in sys.stdin:
    print(line, end="", flush=True)
""")
AGENT = f"{sys.executable} -u {AGENT_PY}"
passed = []


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + ("" if cond else f"\n---\n{detail}\n---"), flush=True)
    passed.append(bool(cond))


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


PORT = free_port()


def http_req(method, path, cookie=None, body=None, headers=None):
    c = http.client.HTTPConnection("127.0.0.1", PORT, timeout=10)
    h = dict(headers or {})
    if cookie:
        h["Cookie"] = cookie
    c.request(method, path, body=body, headers=h)
    r = c.getresponse()
    data = r.read()
    c.close()
    return r.status, {k.lower(): v for k, v in r.getheaders()}, data


class WSClient:
    def __init__(self, path, cookie=None, origin=None):
        self.s = socket.create_connection(("127.0.0.1", PORT), timeout=10)
        key = base64.b64encode(os.urandom(16)).decode()
        lines = [f"GET {path} HTTP/1.1", f"Host: 127.0.0.1:{PORT}", "Upgrade: websocket", "Connection: Upgrade",
                 f"Sec-WebSocket-Key: {key}", "Sec-WebSocket-Version: 13"]
        if cookie:
            lines.append(f"Cookie: {cookie}")
        if origin:
            lines.append(f"Origin: {origin}")
        self.s.sendall(("\r\n".join(lines) + "\r\n\r\n").encode())
        self.buf = b""
        while b"\r\n\r\n" not in self.buf:
            chunk = self.s.recv(4096)
            if not chunk:
                break
            self.buf += chunk
        head, _, self.buf = self.buf.partition(b"\r\n\r\n")
        self.status = int(head.split()[1]) if head else 0

    def send(self, op, data):
        mask, n = os.urandom(4), len(data)
        hdr = bytes([0x80 | op]) + (bytes([0x80 | n]) if n < 126 else bytes([0x80 | 126]) + struct.pack("!H", n))
        self.s.sendall(hdr + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(data)))

    def send_json(self, obj):
        self.send(1, json.dumps(obj).encode())

    def _read(self, n):
        while len(self.buf) < n:
            chunk = self.s.recv(65536)
            if not chunk:
                raise EOFError
            self.buf += chunk
        out, self.buf = self.buf[:n], self.buf[n:]
        return out

    def recv(self, timeout):
        self.s.settimeout(timeout)
        b0, b1 = self._read(2)
        n = b1 & 0x7F
        if n == 126:
            n = struct.unpack("!H", self._read(2))[0]
        elif n == 127:
            n = struct.unpack("!Q", self._read(8))[0]
        return b0 & 0x0F, self._read(n)

    def collect(self, until, timeout=10):
        """Read until until(terminal_bytes, json_messages) is true. Returns (bytes, msgs, ok)."""
        out, msgs, end = bytearray(), [], time.time() + timeout
        while time.time() < end:
            try:
                op, data = self.recv(max(0.05, end - time.time()))
            except (socket.timeout, EOFError):
                break
            if op == 2:
                out += data
            elif op == 1:
                msgs.append(json.loads(data))
            elif op == 8:
                break
            if until(out, msgs):
                return out, msgs, True
        return out, msgs, False

    def close(self):
        self.s.close()


def make_app():
    d = os.path.join(APPS, "demo")
    os.makedirs(os.path.join(d, "viewer"))
    os.makedirs(os.path.join(d, "diagrams"))
    with open(os.path.join(d, "app.json"), "w") as f:
        json.dump({"title": "Demo app", "description": "test", "preview": ["minirex", "preview"],
                   "artifacts": {"dir": "diagrams", "ext": [".mmd"]}}, f)
    with open(os.path.join(d, "viewer", "index.html"), "w") as f:
        f.write("<h1>demo viewer</h1>")
    with open(os.path.join(d, "diagrams", "a.mmd"), "w") as f:
        f.write("flowchart LR\n  a --> b\n")
    os.makedirs(os.path.join(APPS, "Not An App"))
    return d


def fake_transcript(app_dir, conv, prompt, title):
    proj = os.path.join(CLAUDE_DIR, "projects", re.sub(r"[^A-Za-z0-9]", "-", app_dir))
    os.makedirs(proj, exist_ok=True)
    recs = [{"type": "user", "isMeta": True, "message": {"role": "user", "content": "<local-command-caveat>x"}},
            {"type": "user", "message": {"role": "user", "content": prompt}, "cwd": app_dir, "sessionId": conv},
            {"type": "ai-title", "aiTitle": title, "sessionId": conv}]
    with open(os.path.join(proj, conv + ".jsonl"), "w") as f:
        f.write("\n".join(json.dumps(r) for r in recs) + "\n")


def stop_daemon():
    sock = os.path.join(ENV["MINIREX_DIR"], "daemon.sock")
    s = socket.socket(socket.AF_UNIX)
    try:
        s.connect(sock)
        body = json.dumps({"op": "ping"}).encode()
        s.sendall(struct.pack("!BI", 1, len(body)) + body)
        _, n = struct.unpack("!BI", s.recv(5))
        os.kill(json.loads(s.recv(n))["pid"], signal.SIGTERM)
    except (OSError, ValueError):
        pass


def main():
    app_dir = make_app()
    cp = subprocess.Popen([*COPILOT, "--port", str(PORT), "--apps", APPS, "--agent", AGENT],
                          env=ENV, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    token, banner = None, ""
    end = time.time() + 15
    while time.time() < end and token is None:
        line = cp.stdout.readline()
        banner += line
        m = re.search(r"token=(\S+)", line)
        if m:
            token = m.group(1)
    check("copilot starts and prints a token URL", token, banner)
    if not token:
        cp.kill()
        return
    try:
        run(app_dir, token)
    finally:
        cp.terminate()
        try:
            out, _ = cp.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            cp.kill()
            out = ""
        stop_daemon()
        if not all(passed):
            print("--- copilot output ---\n" + banner + (out or ""))


def run(app_dir, token):
    # -- auth
    st, _, _ = http_req("GET", "/")
    check("no token -> 401", st == 401, st)
    st, hdrs, body = http_req("GET", "/icon.svg")
    check("the icon needs no token (like a favicon)", st == 200 and hdrs.get("content-type") == "image/svg+xml"
          and body.startswith(b"<svg"), (st, hdrs))
    st, hdrs, _ = http_req("GET", f"/app/demo?token={token}&conv=new")
    cookie = hdrs.get("set-cookie", "").split(";")[0]
    check("token -> cookie + redirect without the token",
          st == 302 and hdrs.get("location") == "/app/demo?conv=new" and cookie.startswith("minirex_copilot="),
          (st, hdrs))
    st, _, body = http_req("GET", "/app/demo", cookie)
    check("cookie opens the studio page", st == 200 and b"xterm" in body, st)
    st, _, body = http_req("GET", "/api/apps", cookie)
    apps = json.loads(body)
    check("/api/apps lists valid apps only", [a["name"] for a in apps] == ["demo"], apps)

    # -- WebSocket guards
    w = WSClient("/ws/term?app=demo")
    check("WebSocket without cookie -> 401", w.status == 401, w.status)
    w.close()
    w = WSClient("/ws/term?app=demo", cookie, origin="http://evil.example")
    check("cross-origin WebSocket -> 403", w.status == 403, w.status)
    w.close()

    # -- open the app: a new conversation starts the agent with --session-id
    w = WSClient("/ws/term?app=demo&conv=new", cookie, origin=f"http://127.0.0.1:{PORT}")
    check("WebSocket upgrade", w.status == 101, w.status)
    w.send_json({"type": "hello", "rows": 30, "cols": 100})
    out, msgs, ok = w.collect(lambda o, m: re.search(rb"agent-args:.*\n", o) and any(x["type"] == "session" for x in m))
    sess = next((x for x in msgs if x["type"] == "session"), {})
    conv1 = sess.get("conv", "")
    check("agent started with --session-id <new uuid>",
          ok and f"--session-id {conv1}".encode() in out and str(uuid.UUID(conv1)) == conv1, (out, msgs))
    startup = bytes(out)
    if not re.search(rb"own-port \d+\r?\n", startup):    # the whole line: output can arrive split anywhere
        startup += w.collect(lambda o, m: re.search(rb"own-port \d+\r?\n", startup + bytes(o)) is not None)[0]
    check("inherited Claude session markers are stripped from the agent's env", b"nested=no" in startup, startup)
    w.send(2, b"ping-123\r")
    out, _, ok = w.collect(lambda o, m: o.count(b"ping-123") >= 2)
    check("keystrokes reach the agent; its output comes back", ok, out)
    w.send_json({"type": "resize", "rows": 40, "cols": 120})

    # -- the preview server is its own minirex session; its port is discovered and pushed
    def has_preview(x):
        return x["type"] == "ports" and any(p["name"] == "preview" for p in x["ports"])
    _, msgs, ok = w.collect(lambda o, m: any(has_preview(x) for x in m), timeout=10)
    ports = next((x["ports"] for x in reversed(msgs) if has_preview(x)), [])
    check("preview port discovered, pushed to the browser, listed first, named",
          ok and ports[0]["name"] == "preview" and ports[0]["role"] == "service", msgs)
    pport = ports[0]["port"] if ports else 0
    r = subprocess.run([*MINIREX_CMD, "ls"], env=ENV, capture_output=True, text=True)
    check("minirex ls shows the preview's port", f"ports {pport}" in r.stdout, r.stdout)

    # -- a server the agent starts shows up; the agent's own listening socket never does
    m_own = re.search(rb"own-port (\d+)", startup)
    own = int(m_own.group(1)) if m_own else -1
    def has_agent(x):
        return x["type"] == "ports" and any(p["role"] == "agent" for p in x["ports"])
    if not any(has_agent(x) for x in msgs):         # may have arrived with the preview's port already
        msgs = msgs + w.collect(lambda o, m: any(has_agent(x) for x in m), timeout=10)[1]
    latest = next((x["ports"] for x in reversed(msgs) if x["type"] == "ports"), [])
    agent_ports = [p["port"] for p in latest if p["role"] == "agent"]
    check("server started by the agent is exposed", agent_ports and own not in agent_ports, (own, latest))
    check("the agent's own listening port is hidden from the browser and the proxy",
          own > 0 and own not in [p["port"] for p in latest] and http_req("GET", f"/proxy/{own}/", cookie)[0] == 404,
          (own, latest))
    if agent_ports:
        st, _, _ = http_req("GET", f"/proxy/{agent_ports[0]}/", cookie)
        check("proxy reaches the agent's server", st == 200, st)

    # -- proxy
    st, hdrs, _ = http_req("GET", f"/proxy/{pport}", cookie)
    check("/proxy/PORT redirects to /proxy/PORT/", st == 302 and hdrs.get("location") == f"/proxy/{pport}/", st)
    st, _, body = http_req("GET", f"/proxy/{pport}/", cookie)
    check("proxy serves the app's viewer", st == 200 and b"demo viewer" in body, (st, body[:200]))
    st, _, body = http_req("GET", f"/proxy/{pport}/api/state", cookie)
    check("proxy reaches the preview API", st == 200 and json.loads(body)["files"][0]["name"] == "a.mmd", body)
    st, _, _ = http_req("POST", f"/proxy/{pport}/api/status", cookie,
                        body=json.dumps({"file": "a.mmd", "ok": False, "error": "Parse error on line 2"}),
                        headers={"Content-Type": "application/json"})
    try:
        with open(os.path.join(app_dir, ".preview", "status.json")) as f:
            status = json.load(f)
    except OSError as e:
        status = str(e)
    check("render status lands in .preview/status.json for Claude",
          st == 200 and isinstance(status, dict) and status["a.mmd"]["ok"] is False, (st, status))
    st, _, _ = http_req("GET", f"/proxy/{pport}/", None)
    check("proxy needs the cookie too", st == 401, st)
    st, _, _ = http_req("POST", f"/proxy/{pport}/api/status", cookie, body="{}",
                        headers={"Content-Type": "application/json", "Origin": "http://evil.example"})
    check("proxy refuses a request from another site", st == 403, st)
    st, _, _ = http_req("GET", "/proxy/1/", cookie)
    check("proxy refuses ports no copilot session owns", st == 404, st)

    # -- conversations: saved transcripts are listed with their titles and can be resumed
    conv2 = str(uuid.uuid4())
    fake_transcript(app_dir, conv2, "draw the login flow", "Login flow diagram")
    st, _, body = http_req("GET", "/api/apps/demo", cookie)
    convs = {c["id"]: c for c in json.loads(body)["conversations"]}
    check("past conversation listed with its title", convs.get(conv2, {}).get("title") == "Login flow diagram", convs)
    check("running conversation listed as live", convs.get(conv1, {}).get("live") is True, convs)
    w2 = WSClient(f"/ws/term?app=demo&conv={conv2}", cookie)
    w2.send_json({"type": "hello", "rows": 30, "cols": 100})
    out, msgs, ok = w2.collect(lambda o, m: re.search(rb"agent-args:.*\n", o))     # the whole line: print() writes it in pieces
    check("opening a past conversation runs --resume <id>", ok and f"--resume {conv2}".encode() in out, (out, msgs))
    w2.close()

    for bad, why in (("--dangerously-skip-permissions", "bad conversation id"),
                     (str(uuid.uuid4()), "no saved messages")):
        w3 = WSClient(f"/ws/term?app=demo&conv={bad}", cookie)
        w3.send_json({"type": "hello", "rows": 30, "cols": 100})
        _, msgs, ok = w3.collect(lambda o, m: any(x["type"] == "error" for x in m))
        check(f"conv={bad[:12]}... refused ({why})", ok and why in msgs[-1]["error"], msgs)
        w3.close()

    # -- reattach: no new process, the snapshot replays what the agent printed
    w4 = WSClient(f"/ws/term?app=demo&conv={conv1}", cookie)
    w4.send_json({"type": "hello", "rows": 30, "cols": 100})
    out, msgs, ok = w4.collect(lambda o, m: b"ping-123" in o)
    sess4 = next((x for x in msgs if x["type"] == "session"), {})
    check("reattach to a live conversation replays its screen", ok and sess4.get("session") == sess.get("session"),
          (out, msgs))
    w4.close()

    # -- stop from the web: the attached browser sees the exit
    st, _, _ = http_req("POST", "/api/apps/demo/stop", cookie, body=json.dumps({"conv": conv1}),
                        headers={"Content-Type": "application/json"})
    _, msgs, ok = w.collect(lambda o, m: any(x["type"] == "exit" for x in m))
    check("stopping a conversation ends it in the browser", st == 200 and ok, (st, msgs))
    w.close()


if __name__ == "__main__":
    main()
    print(f"\n{sum(passed)}/{len(passed)} passed")
    ok = bool(passed) and all(passed)
    if ok:                          # keep the temp dir (daemon log, app copies) only when something failed
        shutil.rmtree(TMP, ignore_errors=True)
    sys.exit(0 if ok else 1)

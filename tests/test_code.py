"""Tests for code apps and `minirex code`. Run: python3 tests/test_code.py

1. `minirex code` on a git repository: the tree, files, HEAD versions, changes and search
   follow git; nothing outside the directory, inside .git or ignored by git is served, and
   it is read-only. Also a subdirectory of a repository, and a plain directory without git.
2. `minirex app add REPO --code`: no app.json needed; name rules; tickets when bin/tkt exists.
3. copilot with a code app: Claude runs in the repository (with TKT_ACTOR set), the right
   pane gets "code" and "tickets" tabs in that order (tkt with TKT_THEME=dark), and the proxy
   gives a server that checks Host and Origin the way tkt does what it expects, while
   refusing other sites itself.

Isolated MINIREX_DIR and HOME; a fake agent and a fake tkt stand in for Claude and tkt."""
import http.client
import json
import os
import re
import shutil
import subprocess
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import test_copilot as tc  # noqa: E402  (temp dirs, isolated env, HTTP + WebSocket clients)

TMP, check = tc.TMP, tc.check
CONFIG = os.path.join(tc.ENV["MINIREX_DIR"], "copilot.json")
GIT_ENV = dict(os.environ, HOME=TMP, GIT_CONFIG_NOSYSTEM="1", GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.com",
               GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.com")
PNG = bytes.fromhex("89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d49444154789c63"
                    "f8ffff3f0005fe02fea7d6a4c80000000049454e44ae426082")
APP_PY = "def hello():\n    return 'Hello'\n" + "".join(f"x{i} = {i}\n" for i in range(40))
AGENT_PY = os.path.join(TMP, "code_agent.py")
with open(AGENT_PY, "w") as _f:
    _f.write("import os, sys\nprint('cwd=' + os.getcwd())\nprint('actor=' + os.environ.get('TKT_ACTOR', 'none'), flush=True)\n"
             "for line in sys.stdin:\n    print(line, end='', flush=True)\n")
AGENT = f"{sys.executable} -u {AGENT_PY}"

# Answers like `tkt serve`: only Host 127.0.0.1:<its port> (or localhost), and on writes only
# an Origin with that host. It reports what it saw.
FAKE_TKT = f"""#!{sys.executable}
import http.server, json, os, sys
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def handle_any(self):
        port = self.server.server_address[1]
        ok = (f"127.0.0.1:{{port}}", f"localhost:{{port}}")
        host, origin = self.headers.get("Host"), self.headers.get("Origin")
        if host not in ok:
            return self.reply(403, {{"error": "host not allowed", "host": host}})
        if self.command != "GET" and origin is not None and origin.split("//", 1)[-1] not in ok:
            return self.reply(403, {{"error": "origin not allowed", "origin": origin}})
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self.reply(200, {{"ok": True, "path": self.path, "host": host, "origin": origin,
                         "forwarded_host": self.headers.get("X-Forwarded-Host"),
                         "theme": os.environ.get("TKT_THEME")}})
    def reply(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("X-Frame-Options", "DENY")
        self.send_header("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
        self.end_headers()
        self.wfile.write(body)
    do_GET = do_POST = handle_any
if sys.argv[1:2] != ["serve"]:
    sys.exit("fake tkt: only serve")
srv = http.server.HTTPServer(("127.0.0.1", 0), H)
print(json.dumps({{"url": f"http://127.0.0.1:{{srv.server_address[1]}}/", "pid": os.getpid()}}), flush=True)
srv.serve_forever()
"""


def write(path, data):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb" if isinstance(data, bytes) else "w") as f:
        f.write(data)


def git(repo, *args):
    subprocess.run(["git", *args], cwd=repo, env=GIT_ENV, check=True, capture_output=True)


def make_repo(path, tkt=False):
    """A committed repository, then: one file changed, one new, one deleted, one too large."""
    write(os.path.join(path, "README.md"), "# demo\n")
    write(os.path.join(path, "src", "app.py"), APP_PY)
    write(os.path.join(path, "src", "util.js"), "export const x = 1;\n")
    write(os.path.join(path, "docs", "old.md"), "old\n")
    write(os.path.join(path, "docs", "logo.png"), PNG)
    write(os.path.join(path, "data", "blob.bin"), b"\0\1\2" * 100)
    write(os.path.join(path, ".gitignore"), ".env\nnode_modules/\n")
    write(os.path.join(path, ".env"), "SECRET=hello\n")
    write(os.path.join(path, "node_modules", "dep.js"), "hello\n")
    write(os.path.join(TMP, "outside.txt"), "hello from outside\n")
    os.symlink(os.path.join(TMP, "outside.txt"), os.path.join(path, "escape.txt"))
    if tkt:
        write(os.path.join(path, "bin", "tkt"), FAKE_TKT)
        os.chmod(os.path.join(path, "bin", "tkt"), 0o755)
    git(path, "init", "-q", "-b", "main")
    git(path, "add", "-A")
    git(path, "commit", "-qm", "init")
    write(os.path.join(path, "src", "app.py"), APP_PY + "print('hello world')\n")
    write(os.path.join(path, "src", "new.py"), "HELLO = 2\n")
    os.remove(os.path.join(path, "docs", "old.md"))
    write(os.path.join(path, "big.txt"), "y" * (2 * 1024 * 1024 + 10))
    return path


def start_code(root):
    p = subprocess.Popen([sys.executable, tc.MINIREX, "code", root], env=dict(tc.ENV, PORT="0"),
                         stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    line = p.stdout.readline()
    m = re.search(r"127\.0\.0\.1:(\d+)", line)
    return p, int(m.group(1)) if m else 0, line


def get(port, path, method="GET", body=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    c.request(method, path, body=body)
    r = c.getresponse()
    data = r.read()
    c.close()
    try:
        data = json.loads(data)
    except ValueError:
        pass
    return r.status, data, {k.lower(): v for k, v in r.getheaders()}


def q(**kw):
    return "?" + "&".join(f"{k}={v}" for k, v in kw.items())


# --------------------------------------------------------------------------- 1. minirex code
def test_server(repo):
    p, port, line = start_code(repo)
    check("minirex code prints its URL", port > 0, line)
    if not port:
        return p.kill()
    try:
        st, body, _ = get(port, "/")
        check("serves the page, with Monaco from the CDN", st == 200 and b"monaco-editor@" in body, st)
        _, meta, _ = get(port, "/api/meta")
        check("meta: name, git, branch", meta.get("git") is True and meta.get("branch") == "main"
              and meta.get("name") == os.path.basename(repo), meta)
        _, tree, _ = get(port, "/api/tree")
        files = tree.get("files", [])
        check("tree: tracked and new files", all(f in files for f in ("README.md", "src/app.py", "src/new.py", "big.txt",
                                                                       "docs/logo.png", ".gitignore")), files)
        check("tree: nothing ignored, deleted, inside .git, or leading outside",
              not [f for f in files if f in (".env", "node_modules/dep.js", "docs/old.md", "escape.txt")
                   or f.startswith(".git/")], files)
        st, f, _ = get(port, "/api/file" + q(path="src/app.py"))
        check("file: the current text", st == 200 and f.get("text") == APP_PY + "print('hello world')\n", f)
        refused = {}
        for bad in ("../outside.txt", "src/../../outside.txt", ".git/config", ".env", "escape.txt",
                    "node_modules/dep.js", "/etc/passwd", "src\\app.py"):
            refused[bad] = get(port, "/api/file" + q(path=bad))[0]
        check("file: refuses paths outside, into .git, ignored, or through a symlink out", set(refused.values()) == {404},
              refused)
        _, b, _ = get(port, "/api/file" + q(path="data/blob.bin"))
        _, big, _ = get(port, "/api/file" + q(path="big.txt"))
        _, img, _ = get(port, "/api/file" + q(path="docs/logo.png"))
        check("file: binary, too large and image files come without text",
              b.get("binary") and big.get("too_large") and img.get("image") and
              not any("text" in x for x in (b, big)), (b, big, {k: v for k, v in img.items() if k != "text"}))
        st, raw, hdrs = get(port, "/raw/docs/logo.png")
        check("raw: images, sandboxed", st == 200 and raw == PNG and hdrs.get("content-type") == "image/png"
              and "sandbox" in hdrs.get("content-security-policy", ""), (st, hdrs))
        check("raw: only images", get(port, "/raw/src/app.py")[0] == 404 and get(port, "/raw/.env")[0] == 404)
        st, body, hdrs = get(port, "/icon.svg")
        check("the page's icon", st == 200 and hdrs.get("content-type") == "image/svg+xml" and body.startswith(b"<svg"), (st, hdrs))
        st, h, _ = get(port, "/api/head" + q(path="src/app.py"))
        st2 = get(port, "/api/head" + q(path="src/new.py"))[0]
        st3, old, _ = get(port, "/api/head" + q(path="docs/old.md"))
        check("head: the committed text; 404 for a new file; still there for a deleted one",
              st == 200 and h.get("text") == APP_PY and st2 == 404 and st3 == 200 and old.get("text") == "old\n",
              (st, st2, st3, old))
        _, ch, _ = get(port, "/api/changes" + q(open="src/app.py"))
        got = {c["path"]: c["status"] for c in ch.get("changes", [])}
        mtime = os.stat(os.path.join(repo, "src", "app.py")).st_mtime_ns // 1_000_000
        check("changes: modified, new and deleted files, and the open file's mtime",
              got == {"src/app.py": "M", "src/new.py": "?", "docs/old.md": "D", "big.txt": "?"}
              and ch.get("open", {}).get("mtime") == mtime, ch)
        _, s1, _ = get(port, "/api/search" + q(q="hello"))
        hits = sorted((r["path"], r["line"]) for r in s1.get("results", []))
        check("search: ignores case by default, includes new files, skips ignored ones",
              hits == [("src/app.py", 1), ("src/app.py", 2), ("src/app.py", 43), ("src/new.py", 1)], s1)
        _, s2, _ = get(port, "/api/search" + q(q="hello", case=1))
        _, s3, _ = get(port, "/api/search" + q(q="hel%2Bo%5C(", re=1, case=1))
        check("search: case and regular expressions",
              sorted(r["line"] for r in s2.get("results", [])) == [1, 43]
              and [(r["path"], r["line"]) for r in s3.get("results", [])] == [("src/app.py", 1)], (s2, s3))
        check("read-only: no writes", get(port, "/api/file" + q(path="src/app.py"), "PUT", b"x")[0] == 405
              and get(port, "/api/file", "POST", b"{}")[0] == 405)
    finally:
        p.kill()

    p, port, line = start_code(os.path.join(repo, "src"))
    try:
        _, tree, _ = get(port, "/api/tree")
        _, ch, _ = get(port, "/api/changes")
        st, h, _ = get(port, "/api/head" + q(path="app.py"))
        check("a subdirectory of a repository: paths relative to it",
              tree.get("files") == ["app.py", "new.py", "util.js"]
              and {c["path"]: c["status"] for c in ch.get("changes", [])} == {"app.py": "M", "new.py": "?"}
              and st == 200 and h.get("text") == APP_PY, (tree, ch, st))
    finally:
        p.kill()


def test_plain(plain):
    p, port, _ = start_code(plain)
    try:
        _, meta, _ = get(port, "/api/meta")
        _, tree, _ = get(port, "/api/tree")
        _, ch, _ = get(port, "/api/changes")
        _, s, _ = get(port, "/api/search" + q(q="needle"))
        check("without git: browses files, skips node_modules, no changes",
              meta.get("git") is False and tree.get("files") == ["a.txt", "sub/b.py"] and ch.get("changes") == [],
              (meta, tree, ch))
        check("without git: search still works", [(r["path"], r["line"]) for r in s.get("results", [])] == [("sub/b.py", 2)], s)
    finally:
        p.kill()


# --------------------------------------------------------------------------- 2. app add --code
def mrx(*args):
    return subprocess.run([sys.executable, tc.MINIREX, *args], env=tc.ENV, capture_output=True, text=True, timeout=60)


def test_registry(repo, plain):
    r = mrx("app", "add", repo, "--code", "--name", "shop")
    conf = json.load(open(CONFIG))["apps"]
    check("app add --code: a repository without app.json", r.returncode == 0 and
          {"name": "shop", "path": repo, "kind": "code"} in conf and "code, tickets" in r.stdout, (r, conf))
    r = mrx("app", "ls")
    check("app ls marks it as a code app with tickets", re.search(r"shop\s+code, tickets", r.stdout), r.stdout)
    r = mrx("app", "add", plain, "--code")
    check("a plain directory works too, with a note", r.returncode == 0 and "not a git repository" in r.stdout, r)
    odd = os.path.join(TMP, "My.Repo")
    os.makedirs(odd)
    r = mrx("app", "add", odd, "--code")
    check("a directory name that isn't an app name gets a suggestion", r.returncode != 0 and "--name my-repo" in r.stderr, r)
    r = mrx("app", "add", os.path.join(repo, "README.md"), "--code")
    check("--code needs a directory", r.returncode != 0 and "not a directory" in r.stderr, r)
    r = mrx("app", "add", odd, "--code", "--name", "shop")
    check("names still can't clash", r.returncode != 0 and "taken by" in r.stderr, r)


# --------------------------------------------------------------------------- 3. copilot
def open_app(app, cookie, want):
    """Open the app; -> (terminal output, ports) once the named services all have ports."""
    w = tc.WSClient(f"/ws/term?app={app}&conv=new", cookie, origin=f"http://127.0.0.1:{tc.PORT}")
    w.send_json({"type": "hello", "rows": 24, "cols": 80})

    def ports(m):
        return next((x["ports"] for x in reversed(m) if x["type"] == "ports"), [])
    out, msgs, _ = w.collect(lambda o, m: b"actor=" in o and set(want) <= {p["name"] for p in ports(m)}, timeout=20)
    if want == ["code"]:                         # give a tickets tab the chance to (wrongly) show up
        more = w.collect(lambda o, m: False, timeout=2)
        out, msgs = out + more[0], msgs + more[1]
    w.close()
    return out.decode(errors="replace"), ports(msgs)


def test_copilot(repo):
    tc.PORT = tc.free_port()
    cp = subprocess.Popen([*tc.COPILOT, "--port", str(tc.PORT), "--agent", AGENT], env=tc.ENV,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    cookie, end = None, time.time() + 20
    while time.time() < end and not cookie:
        line = cp.stdout.readline()
        m = re.search(r"token=(\S+)", line)
        if m:
            cookie = tc.http_req("GET", f"/?token={m.group(1)}")[1].get("set-cookie", "").split(";")[0]
        if not line and cp.poll() is not None:
            break
    check("copilot starts", cookie)
    if not cookie:
        return cp.kill()
    try:
        _, _, body = tc.http_req("GET", "/api/apps", cookie)
        apps = {a["name"]: a for a in json.loads(body)}
        check("the code app is listed as one", apps.get("shop", {}).get("kind") == "code", apps.keys())
        out, ports = open_app("shop", cookie, ["code", "tickets"])
        check("Claude runs in the repository, with a TKT_ACTOR of its own",
              f"cwd={repo}" in out and re.search(r"actor=claude-[0-9a-f]{8}", out), out)
        names = [p["name"] for p in ports]
        check("the right pane gets code, then tickets", names[:2] == ["code", "tickets"], ports)
        by = {p["name"]: p["port"] for p in ports}
        st, _, body = tc.http_req("GET", f"/proxy/{by.get('code')}/api/meta", cookie)
        check("the code tab browses the repository", st == 200 and json.loads(body).get("name") == os.path.basename(repo),
              (st, body[:200]))
        tport = by.get("tickets")
        st, hdrs, body = tc.http_req("GET", f"/proxy/{tport}/", cookie)
        seen = json.loads(body) if body.startswith(b"{") else {}
        check("a page that refuses all framing (like tkt's) may be framed by copilot's own origin",
              hdrs.get("x-frame-options") == "SAMEORIGIN"
              and hdrs.get("content-security-policy") == "default-src 'none'; frame-ancestors 'self'; base-uri 'none'", hdrs)
        check("a server that checks Host (like tkt) gets 127.0.0.1:<port>; the public host is in X-Forwarded-Host",
              st == 200 and seen.get("host") == f"127.0.0.1:{tport}" and seen.get("forwarded_host") == f"127.0.0.1:{tc.PORT}",
              (st, body))
        check("tkt is asked for its dark theme, by environment (older tkts refuse unknown flags)",
              seen.get("theme") == "dark", seen)
        st, _, body = tc.http_req("POST", f"/proxy/{tport}/api/tickets/x", cookie, body="{}",
                                  headers={"Origin": f"http://127.0.0.1:{tc.PORT}", "Content-Type": "application/json"})
        check("a write from copilot's own page passes its Origin check", st == 200
              and json.loads(body).get("origin") == f"http://127.0.0.1:{tport}", (st, body))
        st, _, _ = tc.http_req("POST", f"/proxy/{tport}/api/tickets/x", cookie, body="{}",
                               headers={"Origin": "http://evil.example", "Content-Type": "application/json"})
        check("copilot refuses a write from another site itself", st == 403, st)
        _, ports = open_app("plain", cookie, ["code"])
        check("no tkt, no tickets tab", [p["name"] for p in ports if p["name"]] == ["code"], ports)
    finally:
        cp.terminate()
        try:
            cp.wait(timeout=5)
        except subprocess.TimeoutExpired:
            cp.kill()


def main():
    repo = make_repo(os.path.join(TMP, "shop-repo"), tkt=True)
    plain = os.path.join(TMP, "plain")
    write(os.path.join(plain, "a.txt"), "a\n")
    write(os.path.join(plain, "sub", "b.py"), "x = 1\nneedle = 2\n")
    write(os.path.join(plain, "node_modules", "x.js"), "needle\n")
    try:
        test_server(repo)
        test_plain(plain)
        test_registry(repo, plain)
        test_copilot(repo)
    finally:
        mrx("daemon", "--stop", "--force")
    print(f"\n{sum(tc.passed)}/{len(tc.passed)} passed")
    ok = bool(tc.passed) and all(tc.passed)
    if ok:
        shutil.rmtree(TMP, ignore_errors=True)
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()

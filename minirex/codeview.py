"""Read-only code browser for a repository: `minirex code [DIR]`. Standard library only.

Copilot runs it as the "code" tab of a code app (`minirex app add REPO --code`). By hand:

    cd my-repo && minirex code          # prints its URL; --port 0 (the default) picks a free port

It serves web/code.html (Monaco, loaded from a CDN) and a small JSON API. Everything is
read-only, stays inside DIR, and skips what git ignores, so ignored files such as .env never
show up. Without git it still browses files, but has no changes, diff or ignore rules.

    GET api/meta                    {"name", "root", "git", "branch", "head"}
    GET api/tree                    {"files": [path, ...], "truncated"}   (git ls-files -co --exclude-standard)
    GET api/changes?open=PATH       {"changes": [{"path", "status", "mtime"}], "open": {"mtime"}}   polled
    GET api/file?path=PATH          {"path", "size", "mtime", "text"}, or "binary"/"too_large" instead of text
    GET api/head?path=PATH          the file as of HEAD, for the diff view; 404 if HEAD doesn't have it
    GET api/search?q=TEXT[&case=1][&re=1]   {"results": [{"path", "line", "text"}], "truncated"}   (git grep)
    GET raw/PATH                    an image's bytes, for showing it in the page

Paths are relative to DIR, with "/" separators. Viewers must use relative URLs: copilot
serves this under /proxy/<port>/.
"""
import http.server
import json
import mimetypes
import os
import subprocess
import sys
import urllib.parse

PAGE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "web", "code.html")
ICON = os.path.join(os.path.dirname(PAGE), "icon.svg")
MAX_TEXT = 2 * 1024 * 1024            # larger files aren't shown
MAX_FILES = 50000
MAX_RESULTS = 300
SKIP_DIRS = {".git", "node_modules", ".venv", "venv", "__pycache__", ".mypy_cache", ".pytest_cache",
             ".ruff_cache", ".tox", ".cache", ".next", "dist", "build", "target"}   # without git only
IMAGES = {".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico", ".bmp", ".avif"}


class Repo:
    def __init__(self, root):
        self.root = os.path.realpath(root)
        self.name = os.path.basename(self.root) or self.root
        r = self.git("rev-parse", "--show-prefix")
        self.is_git = r is not None and r.returncode == 0
        self.prefix = r.stdout.decode().strip() if self.is_git else ""   # "sub/" when DIR is inside a repo

    def git(self, *args, timeout=20):
        try:
            return subprocess.run(["git", *args], cwd=self.root, stdin=subprocess.DEVNULL,
                                  capture_output=True, timeout=timeout)
        except (OSError, subprocess.TimeoutExpired):
            return None

    # -- paths
    def resolve(self, rel):
        """A request's path -> (absolute path, clean relative path), or None if it isn't allowed:
        outside DIR (also through a symlink), inside .git, or ignored by git."""
        rel = rel or ""
        if "\0" in rel or "\\" in rel:
            return None
        parts = [p for p in rel.split("/") if p not in ("", ".")]
        if not parts or any(p in ("..", ".git") for p in parts):
            return None
        clean = "/".join(parts)
        path = os.path.realpath(os.path.join(self.root, *parts))
        if not path.startswith(self.root + os.sep):
            return None
        if self.is_git:
            r = self.git("check-ignore", "-q", "--", clean)
            if r is None or r.returncode == 0:          # 0: ignored
                return None
        return path, clean

    def inside(self, rel):
        """False for a symlink that leads out of DIR."""
        full = os.path.join(self.root, rel)
        return not os.path.islink(full) or os.path.realpath(full).startswith(self.root + os.sep)

    # -- the API
    def meta(self):
        out = {"name": self.name, "root": self.root, "git": self.is_git, "branch": None, "head": None}
        if self.is_git:
            b, h = self.git("rev-parse", "--abbrev-ref", "HEAD"), self.git("rev-parse", "--short", "HEAD")
            out["branch"] = b.stdout.decode().strip() if b and b.returncode == 0 else None
            out["head"] = h.stdout.decode().strip() if h and h.returncode == 0 else None
        return out

    def tree(self):
        if self.is_git:
            r = self.git("ls-files", "-co", "--exclude-standard", "-z", timeout=60)
            names = sorted(set(n for n in (r.stdout.decode(errors="replace").split("\0") if r else []) if n))
            files = [n for n in names if os.path.isfile(os.path.join(self.root, n)) and self.inside(n)]
        else:
            files = []
            for d, dirs, names in os.walk(self.root):
                dirs[:] = sorted(x for x in dirs if x not in SKIP_DIRS)
                rel = os.path.relpath(d, self.root)
                for n in sorted(names):
                    f = n if rel == "." else f"{rel}/{n}".replace(os.sep, "/")
                    if os.path.isfile(os.path.join(d, n)) and self.inside(f):
                        files.append(f)
                if len(files) > MAX_FILES:
                    break
        return {"files": files[:MAX_FILES], "truncated": len(files) > MAX_FILES}

    def changes(self, open_path=None):
        out = []
        if self.is_git:
            r = self.git("status", "--porcelain=v1", "-z", "-uall", "--", ".")
            fields = r.stdout.decode(errors="replace").split("\0") if r and r.returncode == 0 else []
            i = 0
            while i < len(fields):
                f = fields[i]
                i += 1
                if len(f) < 4:
                    continue
                xy, path = f[:2], f[3:]
                if "R" in xy or "C" in xy:
                    i += 1                          # -z puts the old name of a rename next
                if not path.startswith(self.prefix):
                    continue
                rel = path[len(self.prefix):]
                status = ("?" if xy == "??" else "U" if "U" in xy else "D" if "D" in xy else
                          "A" if "A" in xy else "R" if "R" in xy else "M")
                try:
                    mtime = os.stat(os.path.join(self.root, rel)).st_mtime_ns // 1_000_000
                except OSError:
                    mtime = None
                out.append({"path": rel, "status": status, "mtime": mtime})
        res = {"changes": out}
        hit = self.resolve(open_path) if open_path else None
        if hit:
            try:
                res["open"] = {"path": hit[1], "mtime": os.stat(hit[0]).st_mtime_ns // 1_000_000}
            except OSError:
                res["open"] = {"path": hit[1], "mtime": None}
        return res

    @staticmethod
    def text_or_kind(data):
        """{"text": ...}, {"binary": True} or {"too_large": True}."""
        if len(data) > MAX_TEXT:
            return {"too_large": True}
        if b"\0" in data[:8192]:
            return {"binary": True}
        return {"text": data.decode("utf-8", errors="replace")}

    def file(self, rel):
        hit = self.resolve(rel)
        if not hit or not os.path.isfile(hit[0]):
            return None
        path, clean = hit
        st = os.stat(path)
        out = {"path": clean, "size": st.st_size, "mtime": st.st_mtime_ns // 1_000_000,
               "image": os.path.splitext(clean)[1].lower() in IMAGES}
        if st.st_size > MAX_TEXT:
            out["too_large"] = True
        else:
            with open(path, "rb") as f:
                out.update(self.text_or_kind(f.read(MAX_TEXT + 1)))
        return out

    def head(self, rel):
        """The file as of HEAD; also for a file deleted since (resolve() doesn't need it to exist)."""
        hit = self.resolve(rel) if self.is_git else None
        if not hit:
            return None
        r = self.git("show", f"HEAD:./{hit[1]}")
        if not r or r.returncode != 0:
            return None
        return {"path": hit[1], **self.text_or_kind(r.stdout)}

    def search(self, q, case=False, regex=False):
        if not q:
            return {"results": [], "truncated": False}
        args = ["git", "grep", "--untracked" if self.is_git else "--no-index", "-n", "-z", "-I", "--no-color"]
        args += ([] if case else ["-i"]) + (["-E"] if regex else ["-F"]) + ["-e", q, "--", "."]
        if not self.is_git:                         # what the tree leaves out
            args += [f":(exclude,glob)**/{d}/**" for d in sorted(SKIP_DIRS)]
        try:
            p = subprocess.Popen(args, cwd=self.root, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                 stderr=subprocess.PIPE)
        except OSError:
            return {"error": "search needs git"}
        results, truncated = [], False
        try:
            for raw in p.stdout:
                path, _, rest = raw.rstrip(b"\n").partition(b"\0")
                line, _, text = rest.partition(b"\0")
                path = path.decode(errors="replace")
                if path.startswith("./"):
                    path = path[2:]
                if not line.isdigit() or not self.inside(path):
                    continue
                if len(results) >= MAX_RESULTS:
                    truncated = True
                    break
                results.append({"path": path, "line": int(line), "text": text.decode(errors="replace")[:400]})
        finally:
            p.kill()
            err = p.stderr.read().decode(errors="replace").strip()
            p.wait()
        if not results and p.returncode not in (0, 1, -9) and err:
            return {"error": err.splitlines()[-1][:300]}
        return {"results": results, "truncated": truncated}


REPO = None


class Handler(http.server.BaseHTTPRequestHandler):
    server_version = "minirex-code"

    def log_message(self, fmt, *args):
        pass                                        # the page polls; nobody reads this session's output

    def _send(self, code, body, ctype, extra=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def _json(self, obj, code=200):
        self._send(code, json.dumps(obj).encode(), "application/json")

    def do_GET(self):
        u = urllib.parse.urlsplit(self.path)
        route, q = u.path, {k: v[0] for k, v in urllib.parse.parse_qs(u.query).items()}
        try:
            if route in ("/", "/index.html"):
                with open(PAGE, "rb") as f:
                    return self._send(200, f.read(), "text/html; charset=utf-8")
            if route == "/icon.svg":
                with open(ICON, "rb") as f:
                    return self._send(200, f.read(), "image/svg+xml")
            if route == "/api/meta":
                return self._json(REPO.meta())
            if route == "/api/tree":
                return self._json(REPO.tree())
            if route == "/api/changes":
                return self._json(REPO.changes(q.get("open")))
            if route == "/api/file":
                out = REPO.file(q.get("path"))
                return self._json(out) if out else self._json({"error": "no such file"}, 404)
            if route == "/api/head":
                out = REPO.head(q.get("path", ""))
                return self._json(out) if out else self._json({"error": "not in HEAD"}, 404)
            if route == "/api/search":
                return self._json(REPO.search(q.get("q", ""), q.get("case") == "1", q.get("re") == "1"))
            if route.startswith("/raw/"):
                hit = REPO.resolve(urllib.parse.unquote(route[5:]))
                if not hit or os.path.splitext(hit[0])[1].lower() not in IMAGES or not os.path.isfile(hit[0]):
                    return self._json({"error": "not an image"}, 404)
                with open(hit[0], "rb") as f:
                    body = f.read(MAX_TEXT * 10)
                # An SVG opened on its own is a document: keep any script in it from running.
                return self._send(200, body, mimetypes.guess_type(hit[0])[0] or "application/octet-stream",
                                  {"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; sandbox"})
            return self._json({"error": "not found"}, 404)
        except (BrokenPipeError, ConnectionResetError):
            return None

    def _read_only(self):
        self._json({"error": "read-only"}, 405)

    do_POST = do_PUT = do_PATCH = do_DELETE = _read_only


def main(root=".", port=0):
    global REPO
    if not os.path.isdir(root):
        sys.exit(f"minirex code: {root} is not a directory")
    REPO = Repo(root)
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", port), Handler)
    srv.daemon_threads = True
    print(f"code: {REPO.root}{'' if REPO.is_git else ' (not a git repository)'} on "
          f"http://127.0.0.1:{srv.server_address[1]}/", flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    return 0

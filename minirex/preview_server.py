#!/usr/bin/env python3
"""Live-preview server for file-based copilot apps: `minirex preview`. Standard library only.

Run it from an app directory. Copilot does this for you, as its own minirex session, when
app.json says "preview": ["minirex", "preview"]. By hand:

    cd my-app && PORT=0 minirex preview

It serves the app's ./viewer/ and a tiny JSON API over the artifact files that
app.json names ("artifacts": {"dir": ..., "ext": [...]}):

    GET  api/state            {"files": [{"name", "mtime", "size"}], ...}   viewers poll this
    GET  api/file?name=X      raw file content
    PUT  api/file?name=X      replace the file (the Excalidraw viewer saves your edits)
    POST api/status           {"file", "ok", "error", "warnings", "info"} -> .preview/status.json,
                              which Claude reads to find out whether its last edit rendered
    GET  files/<path>         any file under the artifacts directory, read-only: images in a
                              deck, CSV data behind a chart, animation modules
    GET  kit/<file>           the shared viewer kit (viewer-kit/ next to this file)
    GET  <anything else>      viewer/ first, then the artifacts directory, so a relative
                              image or data path in an artifact just works

PORT=0 lets the OS pick a free port; copilot finds it through minirex's port
discovery, so several apps never fight over a port. Viewers must use relative
URLs: copilot serves this server under /proxy/<port>/.
"""
import http.server
import json
import os
import sys
import time
import urllib.parse

APP_DIR = os.getcwd()
with open(os.path.join(APP_DIR, "app.json")) as f:
    CONF = json.load(f)
ART = CONF.get("artifacts", {})
ART_DIR = os.path.join(APP_DIR, ART.get("dir", "."))
EXTS = tuple(ART.get("ext", [])) or ("",)
VIEWER = os.path.join(APP_DIR, "viewer")
KIT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "viewer-kit")
STATUS = os.path.join(APP_DIR, ".preview", "status.json")
MAX_BODY = 20 * 1024 * 1024


def artifact_path(name):
    """Only plain file names inside the artifacts directory, with an allowed extension."""
    if not name or name != os.path.basename(name) or name.startswith(".") or not name.endswith(EXTS):
        return None
    return os.path.join(ART_DIR, name)


def contained_file(root, rel):
    """A file under root, by relative URL path; no dot-files, nothing outside root."""
    rel = urllib.parse.unquote(rel)
    parts = [p for p in rel.split("/") if p]
    if not parts or any(p.startswith(".") or "\\" in p for p in parts):
        return None
    root = os.path.realpath(root)
    path = os.path.realpath(os.path.join(root, *parts))
    return path if path.startswith(root + os.sep) and os.path.isfile(path) else None


def state():
    files = []
    if os.path.isdir(ART_DIR):
        for name in sorted(os.listdir(ART_DIR)):
            path = artifact_path(name)
            if path and os.path.isfile(path):
                st = os.stat(path)
                files.append({"name": name, "mtime": st.st_mtime_ns // 1_000_000, "size": st.st_size})
    return {"app": CONF.get("title", ""), "dir": ART.get("dir", "."), "ext": list(EXTS), "files": files}


def write_atomic(path, data):
    tmp = f"{path}.tmp{os.getpid()}"
    with open(tmp, "wb") as f:
        f.write(data)
    os.replace(tmp, path)


class Handler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, directory=VIEWER, **kwargs)

    def log_message(self, fmt, *args):
        if "api/state" not in self.requestline:       # viewers poll this every second
            super().log_message(fmt, *args)

    def end_headers(self):
        self.send_header("Cache-Control", "no-store")
        super().end_headers()

    def _json(self, obj, code=200):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        if n > MAX_BODY:
            raise ValueError("body too large")
        return self.rfile.read(n)

    def _name(self):
        q = urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query)
        return artifact_path((q.get("name") or [""])[0])

    def do_GET(self):
        route = urllib.parse.urlsplit(self.path).path
        if route == "/api/state":
            return self._json(state())
        if route == "/api/file":
            path = self._name()
            if not path or not os.path.isfile(path):
                return self._json({"error": "no such file"}, 404)
            with open(path, "rb") as f:
                body = f.read()
            self.send_response(200)
            self.send_header("Content-Type", "text/plain; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return None
        for prefix, root in (("/files/", ART_DIR), ("/kit/", KIT)):
            if route.startswith(prefix):
                path = contained_file(root, route[len(prefix):])
                if not path:
                    return self._json({"error": "no such file"}, 404)
                return self._send_file(path)
        if not os.path.exists(self.translate_path(self.path)):
            path = contained_file(ART_DIR, route)
            if path:
                return self._send_file(path)
        return super().do_GET()

    def _send_file(self, path):
        with open(path, "rb") as f:
            body = f.read()
        self.send_response(200)
        self.send_header("Content-Type", self.guess_type(path))
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_PUT(self):
        if urllib.parse.urlsplit(self.path).path != "/api/file":
            return self._json({"error": "not found"}, 404)
        path = self._name()
        if not path:
            return self._json({"error": "bad file name"}, 400)
        os.makedirs(ART_DIR, exist_ok=True)
        write_atomic(path, self._body())
        st = os.stat(path)
        return self._json({"ok": True, "mtime": st.st_mtime_ns // 1_000_000, "size": st.st_size})

    def do_POST(self):
        if urllib.parse.urlsplit(self.path).path != "/api/status":
            return self._json({"error": "not found"}, 404)
        report = json.loads(self._body() or b"{}")
        name = report.get("file")
        if not artifact_path(name):
            return self._json({"error": "bad file name"}, 400)
        try:
            with open(STATUS) as f:
                status = json.load(f)
        except (OSError, ValueError):
            status = {}
        entry = {"ok": bool(report.get("ok")), "error": report.get("error"),
                 "checked": time.strftime("%Y-%m-%dT%H:%M:%S")}
        if report.get("warnings"):
            entry["warnings"] = [str(w)[:500] for w in report["warnings"][:20]]
        if isinstance(report.get("info"), dict):
            entry.update({k: v for k, v in report["info"].items() if k not in entry})
        status[name] = entry
        os.makedirs(os.path.dirname(STATUS), exist_ok=True)
        write_atomic(STATUS, (json.dumps(status, indent=2) + "\n").encode())
        return self._json({"ok": True})


def main():
    port = int(os.environ.get("PORT", "0"))
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", port), Handler)
    srv.daemon_threads = True
    print(f"preview: {CONF.get('title', APP_DIR)} on http://127.0.0.1:{srv.server_address[1]}/  "
          f"(artifacts: {os.path.relpath(ART_DIR, APP_DIR)}/*{'|'.join(EXTS)})", flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    sys.exit(main())

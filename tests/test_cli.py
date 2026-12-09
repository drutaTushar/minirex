"""Tests for the `minirex` command line and the package. Run: python3 tests/test_cli.py

1. --version, assets, help; local commands refuse --host; `preview` needs an app directory.
2. `minirex app add|rm|ls`: the config file, name rules, clashes, directories of apps.
3. `minirex daemon --stop` refuses while sessions run; `--restart --force` replaces the daemon.
4. copilot without --apps serves the configured list, sees `minirex app add` without a restart,
   and runs an app outside the checkout whose preview is `["minirex", "preview"]`.
5. If uv is installed: the package installs (into temp dirs only), and the installed minirex
   serves copilot's page, starts its own daemon, and runs an app's preview from the package.

Everything uses an isolated MINIREX_DIR and HOME; nothing touches your daemon or ~/.local/bin."""
import json
import os
import re
import shutil
import subprocess
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import test_copilot as tc  # noqa: E402  (temp dirs, isolated env, HTTP + WebSocket clients)

ROOT, TMP, check = tc.ROOT, tc.TMP, tc.check
CONFIG = os.path.join(tc.ENV["MINIREX_DIR"], "copilot.json")
AGENT = f"{sys.executable} -c \"import sys, time; print('agent-up', flush=True); time.sleep(600)\""
VERSION = re.search(r'^VERSION = "([^"]+)"', open(os.path.join(ROOT, "minirex", "core.py")).read(), re.M).group(1)


def mrx(*args, env=None, cwd=None, exe=None):
    cmd = [exe] if exe else [sys.executable, tc.MINIREX]
    return subprocess.run(cmd + list(args), env=env or tc.ENV, cwd=cwd, capture_output=True, text=True, timeout=60)


def make_project_app(name, title):
    """A file-based app living in some other project, using the packaged preview server."""
    d = os.path.join(TMP, "projects", name, "copilot")
    for sub in ("viewer", "specs"):
        os.makedirs(os.path.join(d, sub))
    with open(os.path.join(d, "app.json"), "w") as f:
        json.dump({"title": title, "preview": ["minirex", "preview"], "artifacts": {"dir": "specs", "ext": [".yaml"]}}, f)
    with open(os.path.join(d, "viewer", "index.html"), "w") as f:
        f.write(f"<h1>{name} viewer</h1>")
    with open(os.path.join(d, "specs", "a.yaml"), "w") as f:
        f.write("a: 1\n")
    return d


# --------------------------------------------------------------------------- 1. basics
def test_basics():
    r = mrx("--version")
    check("--version prints the package version", r.stdout.strip() == f"minirex {VERSION}", r)
    r = mrx("-h")
    check("help lists copilot, app, preview and assets", all(c in r.stdout for c in ("copilot", "app", "preview", "assets")), r.stdout)
    r = mrx("assets")
    a = r.stdout.strip()
    check("assets points at the helper files",
          all(os.path.isfile(os.path.join(a, f)) for f in ("vite-copilot.mjs", "viewer-kit/kit.js", "web/copilot.html")), a)
    r = mrx("--host", "nobody@nowhere", "copilot")
    check("local commands refuse --host", r.returncode != 0 and "runs on this machine" in r.stderr, r)
    r = mrx("preview", cwd=TMP)
    check("preview outside an app directory says so", r.returncode != 0 and "no app.json" in r.stderr, r)


# --------------------------------------------------------------------------- 2. app registry
def test_registry(orders, billing):
    r = mrx("app", "ls")
    check("no config: a checkout lists its example apps", "no config yet" in r.stdout and "mermaid" in r.stdout, r.stdout)
    r = mrx("app", "add", orders, "--name", "orders")
    conf = json.load(open(CONFIG))["apps"]
    check("app add writes the config, keeping the examples it showed",
          r.returncode == 0 and conf[0]["path"].endswith("/apps") and conf[1] == {"name": "orders", "path": orders}, (r, conf))
    r = mrx("app", "add", orders, "--name", "again")
    check("adding the same path twice is refused", r.returncode != 0 and "already in the list" in r.stderr, r)
    r = mrx("app", "add", billing, "--name", "orders")
    check("a name clash is refused, with a hint", r.returncode != 0 and "taken by" in r.stderr and "--name" in r.stderr, r)
    r = mrx("app", "add", billing, "--name", "Bad Name")
    check("invalid app names are refused", r.returncode != 0 and "valid app name" in r.stderr, r)
    r = mrx("app", "add", os.path.join(TMP, "projects"))
    check("a directory without apps is refused", r.returncode != 0 and "no app.json" in r.stderr, r)
    r = mrx("app", "rm", "mermaid")
    check("an app from a directory of apps can't be removed alone", r.returncode != 0 and "directory of apps" in r.stderr, r)
    r = mrx("app", "ls")
    check("app ls shows the configured apps", CONFIG in r.stdout and "orders" in r.stdout and "mermaid" in r.stdout, r.stdout)
    r = mrx("app", "rm", "orders")
    r2 = mrx("app", "add", orders, "--name", "orders")
    check("app rm by name, then add again", r.returncode == 0 and r2.returncode == 0, (r, r2))


# --------------------------------------------------------------------------- 3. daemon lifecycle
def test_daemon():
    r = mrx("daemon")
    check("daemon reports its version and pid", f"minirex daemon {VERSION} running" in r.stdout, r)
    pid1 = re.search(r"pid (\d+)", r.stdout)
    mrx("new", "s1", "-d", "--", "sleep", "300")
    r = mrx("daemon", "--stop")
    check("daemon --stop refuses while sessions run", r.returncode != 0 and "s1" in r.stderr and "--force" in r.stderr, r)
    r = mrx("daemon", "--restart", "--force")
    pid2 = re.search(r"running \(pid (\d+)", r.stdout)
    ls = mrx("ls")
    check("daemon --restart --force ends the sessions and starts a new daemon",
          "ending 1 session" in r.stdout and pid1 and pid2 and pid1.group(1) != pid2.group(1) and "no sessions" in ls.stdout,
          (r, ls))
    r = mrx("daemon", "--stop")
    check("daemon --stop with no sessions", r.returncode == 0 and "stopped" in r.stdout and "no daemon" in mrx("daemon", "--stop").stdout, r)


# --------------------------------------------------------------------------- 4/5. copilot
def start_copilot(cmd, env):
    tc.PORT = tc.free_port()
    cp = subprocess.Popen(cmd + ["--port", str(tc.PORT), "--agent", AGENT], env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    banner, end = "", time.time() + 20
    while time.time() < end:
        line = cp.stdout.readline()
        banner += line
        m = re.search(r"token=(\S+)", line)
        if m:
            st, hdrs, _ = tc.http_req("GET", f"/?token={m.group(1)}")
            return cp, hdrs.get("set-cookie", "").split(";")[0], banner
        if not line and cp.poll() is not None:
            break
    return cp, None, banner


def stop_copilot(cp):
    cp.terminate()
    try:
        cp.wait(timeout=5)
    except subprocess.TimeoutExpired:
        cp.kill()


def app_names(cookie):
    st, _, body = tc.http_req("GET", "/api/apps", cookie)
    return [a["name"] for a in json.loads(body)] if st == 200 else []


def open_preview(app, cookie):
    """Open the app (starts the fake agent and the preview); -> (preview port, its cmd)."""
    w = tc.WSClient(f"/ws/term?app={app}&conv=new", cookie, origin=f"http://127.0.0.1:{tc.PORT}")
    w.send_json({"type": "hello", "rows": 24, "cols": 80})

    def preview(m):
        return next((p for x in m if x["type"] == "ports" for p in x["ports"] if p["name"] == "preview"), None)
    _, msgs, _ = w.collect(lambda o, m: preview(m) is not None, timeout=15)
    w.close()
    p = preview(msgs)
    return (p["port"], p.get("cmd", "")) if p else (None, msgs)


def test_copilot_config(billing):
    cp, cookie, banner = start_copilot(list(tc.COPILOT), tc.ENV)
    check("copilot without --apps starts from the config", cookie and CONFIG in banner, banner)
    if not cookie:
        return stop_copilot(cp)
    try:
        names = app_names(cookie)
        check("copilot serves the configured apps", "orders" in names and "mermaid" in names, names)
        mrx("app", "add", billing, "--name", "billing")
        names = app_names(cookie)
        check("minirex app add shows up without restarting copilot", "billing" in names, names)
        port, cmd = open_preview("orders", cookie)
        st, _, body = tc.http_req("GET", f"/proxy/{port}/", cookie) if port else (0, {}, b"")
        check('an app in another project gets its ["minirex", "preview"] server', st == 200 and b"orders viewer" in body, (port, cmd, st))
    finally:
        stop_copilot(cp)
        mrx("daemon", "--stop", "--force")


def test_installed(orders):
    uv = shutil.which("uv")
    if not uv:
        print("SKIP install test: uv not found")
        return
    tools, bindir = os.path.join(TMP, "uv-tools"), os.path.join(TMP, "uv-bin")
    env = dict(tc.ENV, UV_TOOL_DIR=tools, UV_TOOL_BIN_DIR=bindir, MINIREX_DIR=os.path.join(TMP, "mrx-installed"))
    env["HOME"] = os.environ.get("HOME", TMP)     # uv's cache and Python downloads live there
    # --reinstall: uv caches a local directory's build until pyproject.toml changes
    r = subprocess.run([uv, "tool", "install", "--reinstall", ROOT], env=env, capture_output=True, text=True, timeout=300)
    exe = os.path.join(bindir, "minirex")
    for leftover in ("build", "minirex.egg-info"):                       # setuptools' in-tree leftovers
        shutil.rmtree(os.path.join(ROOT, leftover), ignore_errors=True)
    check("uv tool install builds and installs the minirex command", r.returncode == 0 and os.path.exists(exe), r.stderr[-800:])
    if not os.path.exists(exe):
        return
    env["HOME"] = TMP
    r = mrx("--version", env=env, exe=exe)
    check("the installed minirex runs", r.stdout.strip() == f"minirex {VERSION}", r)
    assets = mrx("assets", env=env, exe=exe).stdout.strip()
    check("the package carries the page, the viewer kit and the Vite plugin",
          assets.startswith(tools) and all(os.path.isfile(os.path.join(assets, f)) for f in ("web/copilot.html", "web/code.html", "web/icon.svg", "viewer-kit/kit.js", "vite-copilot.mjs")),
          assets)
    cp, cookie, banner = start_copilot([exe, "copilot", "--apps", orders], env)
    try:
        st, _, body = tc.http_req("GET", "/", cookie) if cookie else (0, {}, b"")
        check("installed copilot serves its page", st == 200 and b"xterm" in body, (st, banner))
        if not cookie:
            return
        check("--apps takes a single app directory too", app_names(cookie) == ["copilot"], app_names(cookie))
        port, cmd = open_preview("copilot", cookie)
        st, _, body = tc.http_req("GET", f"/proxy/{port}/", cookie) if port else (0, {}, b"")
        st2, _, _ = tc.http_req("GET", f"/proxy/{port}/kit/kit.js", cookie) if port else (0, {}, b"")
        check("the preview runs from the installed package and serves the kit",
              st == 200 and b"orders viewer" in body and st2 == 200 and tools in cmd, (port, cmd, st, st2))
        daemon = mrx("daemon", env=env, exe=exe).stdout
        check("the installed minirex started its own daemon", f"minirex daemon {VERSION}" in daemon, daemon)
    finally:
        stop_copilot(cp)
        mrx("daemon", "--stop", "--force", env=env, exe=exe)


def main():
    orders = make_project_app("orders", "Orders")
    billing = make_project_app("billing", "Billing")
    try:
        test_basics()
        test_registry(orders, billing)
        test_daemon()
        test_copilot_config(billing)
        test_installed(orders)
    finally:
        mrx("daemon", "--stop", "--force")
    print(f"\n{sum(tc.passed)}/{len(tc.passed)} passed")
    ok = bool(tc.passed) and all(tc.passed)
    if ok:
        shutil.rmtree(TMP, ignore_errors=True)
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()

"""Where copilot finds its apps.

An app is a directory with an app.json. Copilot reads a list of *sources*; each source is
one app directory, a directory of apps (each subdirectory with an app.json), or a code
repository added with --code, which needs no app.json at all:

    ~/.minirex/copilot.json      {"apps": [{"name": "orders", "path": "/home/me/orders/copilot"},
                                           {"path": "/home/me/minirex/apps"},
                                           {"name": "shop", "path": "/home/me/shop", "kind": "code"}]}

A code app runs Claude in the repository and shows `minirex code` (a read-only code
browser) on the right, plus tkt's board when the repository has tkt (bin/tkt, or `tkt` on
PATH and a .tickets directory). Its definition lives here, in code_app(), so fixes reach
every repository with an upgrade of minirex; nothing is copied into the repository.

`minirex app add|rm|ls` edits and shows that list; `minirex copilot --apps DIR` replaces it
for one run. With no config file, a git checkout of minirex serves its example apps.
The list is re-read on every request, so copilot picks up changes without a restart.
"""
import json
import os
import re
import shutil
import sys

from . import core as mrx

APP_NAME = re.compile(r"^[a-z0-9][a-z0-9_-]{0,40}$")
CONFIG = os.path.join(mrx.BASE_DIR, "copilot.json")
PKG = os.path.dirname(os.path.abspath(__file__))
_CHECKOUT = os.path.dirname(PKG)
CHECKOUT_APPS = os.path.join(_CHECKOUT, "apps")


def default_sources():
    """No config yet: the example apps, when running from a git checkout of minirex."""
    if os.path.isfile(os.path.join(_CHECKOUT, "pyproject.toml")) and os.path.isdir(CHECKOUT_APPS):
        return [{"path": CHECKOUT_APPS}]
    return []


def read_config():
    """The config's source list, or None when there is no config file."""
    try:
        with open(CONFIG) as f:
            conf = json.load(f)
    except FileNotFoundError:
        return None
    except (OSError, ValueError) as e:
        raise SystemExit(f"minirex: cannot read {CONFIG}: {e}") from None
    apps = conf.get("apps") if isinstance(conf, dict) else None
    if not isinstance(apps, list):
        raise SystemExit(f'minirex: {CONFIG} must look like {{"apps": [{{"path": "..."}}]}}')
    return [s for s in apps if isinstance(s, dict) and s.get("path")]


def sources(cli_paths=None):
    """cli_paths: copilot's --apps values, which replace the configured list."""
    if cli_paths:
        return [{"path": os.path.abspath(os.path.expanduser(p))} for p in cli_paths]
    conf = read_config()
    return default_sources() if conf is None else conf


def is_app_dir(path):
    return os.path.isfile(os.path.join(path, "app.json"))


def tkt_command(repo):
    """How to run tkt in this repository, or None: the project's bin/tkt (what tkt's installer
    puts there), else a `tkt` on PATH if the repository has tickets."""
    local = os.path.join(repo, "bin", "tkt")
    if os.path.isfile(local) and os.access(local, os.X_OK):
        return local
    if os.path.isdir(os.path.join(repo, ".tickets")):
        return shutil.which("tkt")
    return None


def code_app(name, path):
    """The manifest of a code app: Claude in the repository; the code browser, and tickets."""
    services = [{"name": "code", "run": ["minirex", "code"]}]
    tkt = tkt_command(path)
    if tkt:
        services.append({"name": "tickets", "run": [tkt, "serve"]})
    return {"title": name, "kind": "code",
            "description": f"{path}: read the code on the right" + (", and the tickets" if tkt else "")
                           + " while Claude works in the repository.",
            "services": services, "empty": "Starting the code browser…"}


def load_apps(srcs):
    """-> ({name: manifest + name + dir}, [problems]). The first app with a given name wins."""
    apps, problems = {}, []

    def add(name, path, conf=None):
        if not APP_NAME.match(name):
            problems.append(f"{path}: app name {name!r} must match {APP_NAME.pattern} (use a name in the config)")
            return
        try:
            if conf is None:
                with open(os.path.join(path, "app.json")) as f:
                    conf = json.load(f)
            if not isinstance(conf, dict):
                raise ValueError("app.json must be a JSON object")
        except (OSError, ValueError) as e:
            problems.append(f"{path}: skipped: {e}")
            return
        real = os.path.realpath(path)
        if name in apps:
            if apps[name]["dir"] != real:
                problems.append(f"{path}: skipped: the name {name!r} is taken by {apps[name]['dir']}")
            return
        conf.update(name=name, dir=real)
        apps[name] = conf

    for s in srcs:
        path = os.path.expanduser(str(s["path"]))
        if s.get("kind") == "code":
            name = str(s.get("name") or os.path.basename(os.path.normpath(path)))
            if os.path.isdir(path):
                add(name, path, code_app(name, os.path.realpath(path)))
            else:
                problems.append(f"{path}: not found")
        elif is_app_dir(path):
            add(str(s.get("name") or os.path.basename(os.path.normpath(path))), path)
        elif os.path.isdir(path):
            for name in sorted(os.listdir(path)):
                if is_app_dir(os.path.join(path, name)):
                    add(name, os.path.join(path, name))
        else:
            problems.append(f"{path}: not found")
    return apps, problems


def _write_config(srcs):
    os.makedirs(mrx.BASE_DIR, mode=0o700, exist_ok=True)
    tmp = CONFIG + ".tmp"
    with open(tmp, "w") as f:
        json.dump({"apps": srcs}, f, indent=2)
        f.write("\n")
    os.replace(tmp, CONFIG)


def _in_git(path):
    import subprocess
    try:
        return subprocess.run(["git", "rev-parse", "--git-dir"], cwd=path, capture_output=True).returncode == 0
    except OSError:
        return False


def _same_path(a, b):
    return os.path.realpath(os.path.expanduser(a)) == os.path.realpath(os.path.expanduser(b))


# ---------------------------------------------------------------------------
# minirex app add|rm|ls
# ---------------------------------------------------------------------------
def cmd_ls(_args):
    conf = read_config()
    srcs = default_sources() if conf is None else conf
    apps, problems = load_apps(srcs)
    where = CONFIG if conf is not None else "no config yet; " + (
        "the example apps of this checkout" if srcs else "add one with `minirex app add PATH`")
    print(f"apps ({where}):")
    width = max([len(n) for n in apps] + [4])
    for name, app in apps.items():
        what = app.get("title") or ""
        if app.get("kind") == "code":
            what = "code" + ", tickets" * any(x["name"] == "tickets" for x in app["services"])
        print(f"  {name:<{width}}  {what}\n  {'':<{width}}  {app['dir']}")
    if not apps:
        print("  none")
    for p in problems:
        print(f"  ! {p}", file=sys.stderr)


def cmd_add(args):
    path = os.path.abspath(os.path.expanduser(args.path))
    conf = read_config()
    srcs = default_sources() if conf is None else conf    # adding keeps what copilot shows today
    if any(_same_path(s["path"], path) for s in srcs):
        sys.exit(f"minirex: {path} is already in the list")
    single = args.code or is_app_dir(path)
    if single:
        if not os.path.isdir(path):
            sys.exit(f"minirex: {path} is not a directory")
        name = args.name or os.path.basename(path)
        if not APP_NAME.match(name):
            hint = re.sub(r"[^a-z0-9_-]+", "-", name.lower()).strip("-_")[:41] or "NAME"
            sys.exit(f"minirex: {name!r} isn't a valid app name ({APP_NAME.pattern}); pass --name, e.g. --name {hint}")
        entry = {"name": name, "path": path, **({"kind": "code"} if args.code else {})}
    elif os.path.isdir(path):
        if args.name:
            sys.exit(f"minirex: {path} has no app.json; it is added as a directory of apps, so --name doesn't apply")
        if not any(is_app_dir(os.path.join(path, n)) for n in os.listdir(path)):
            sys.exit(f"minirex: {path} has no app.json, and no subdirectory with one")
        entry = {"path": path}
    else:
        sys.exit(f"minirex: {path} is not a directory")
    existing, old_problems = load_apps(srcs)
    added, problems = load_apps(srcs + [entry])
    fresh = [p for p in problems if p not in old_problems]
    if fresh and (single or not [n for n in added if n not in existing]):
        hint = "\n  pass --name to pick another name" if any("is taken by" in p for p in fresh) else ""
        sys.exit("minirex: " + "\n  ".join(fresh) + hint)
    for p in fresh:                                        # a directory of apps: add the good ones
        print(f"  ! {p}", file=sys.stderr)
    _write_config(srcs + [entry])
    new = [n for n in added if n not in existing]
    print(f"added {', '.join(new)} ({path})" if new else f"added {path}")
    if args.code:
        app = added[entry["name"]]
        tabs = ", ".join(x["name"] for x in app["services"])
        print(f"  a code app: Claude runs in {path}; the right pane shows {tabs}"
              + ("" if _in_git(path) else
                 "\n  (not a git repository: no changes, diff or ignore rules in the code browser)"))
    print("copilot shows it on the next page load; no restart needed")


def cmd_rm(args):
    conf = read_config()
    if conf is None:
        sys.exit(f"minirex: no config yet ({CONFIG}); nothing to remove")
    keep = [s for s in conf if not (s.get("name") == args.target or _same_path(s["path"], args.target)
                                    or (not s.get("name") and is_app_dir(s["path"])
                                        and os.path.basename(os.path.normpath(s["path"])) == args.target))]
    if len(keep) == len(conf):
        apps, _ = load_apps(conf)
        if args.target in apps:
            sys.exit(f"minirex: {args.target} comes from a directory of apps; remove that directory "
                     f"(`minirex app rm {os.path.dirname(apps[args.target]['dir'])}`)")
        sys.exit(f"minirex: {args.target} isn't in the list (see `minirex app ls`)")
    _write_config(keep)
    print(f"removed {args.target}")


def main(argv):
    import argparse
    ap = argparse.ArgumentParser(prog="minirex app", description="The apps copilot serves (" + CONFIG + ").")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("ls", help="list the apps copilot will serve")
    p = sub.add_parser("add", help="add an app directory, a directory of apps, or (--code) a repository")
    p.add_argument("path")
    p.add_argument("--name", help="the app's name in copilot (default: the directory name)")
    p.add_argument("--code", action="store_true",
                   help="a code app: Claude works in this repository; the right pane shows a read-only code "
                        "browser, and tkt's board if the repository has tkt. Needs no app.json")
    p = sub.add_parser("rm", help="remove an app by name or path")
    p.add_argument("target")
    args = ap.parse_args(argv)
    {"ls": cmd_ls, "add": cmd_add, "rm": cmd_rm}[args.cmd](args)

"""End-to-end tests. Run: python3 tests/test_minirex.py   (needs: pip install pyte)"""
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from harness import FakeTerminal, mr, MINIREX  # noqa: E402

TMP = tempfile.mkdtemp(prefix="mrx-")
ENV = dict(os.environ, MINIREX_DIR=TMP, TERM="xterm-256color", PS1="mrx$ ", HOME=TMP)
passed = []


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + ("" if cond else f"\n---\n{detail}\n---"))
    passed.append(cond)


def main():
    # 1. create a detached bash session; the daemon auto-starts
    r = mr("new", "work", "-d", "--record", "--", "bash", "--norc", "--noprofile", env=ENV)
    check("new -d creates a session", r.returncode == 0 and "created work" in r.stdout, r.stderr)
    r = mr("ls", env=ENV)
    check("ls lists it", "work" in r.stdout and "bash" in r.stdout, r.stdout + r.stderr)

    # 2. start a debug watcher in the background, writing to a file
    dbg_out = open(os.path.join(TMP, "debug.txt"), "w")
    dbg = subprocess.Popen([sys.executable, MINIREX, "debug", "work", "--no-color"], stdout=dbg_out,
                           stderr=subprocess.STDOUT, env=ENV)
    time.sleep(0.5)

    # 3. attach from a fake terminal, type a command, see the output on its screen
    t = FakeTerminal(["attach", "work"], env=ENV)
    check("attach shows the prompt", t.wait_for("mrx$"), t.text())
    t.send(b"echo hello-$((6*7))\r")
    check("typed command runs in the app PTY", t.wait_for("hello-42"), t.text())
    t.send(b"tput cols; tput lines\r")
    check("app sees the client's size (100x30)", t.wait_for("100\n") or ("100" in t.text() and "30" in t.text()), t.text())

    # 4. detach with Ctrl-]
    t.send(b"\x1d")
    t.pump(1)
    check("Ctrl-] detaches", "detached" in t.text(), t.text())
    t.close()

    # 5. while detached, the session keeps running
    r = mr("ls", env=ENV)
    check("session survives detach", "work" in r.stdout and "0 attached" in r.stdout, r.stdout)

    # 6. reattach at a different size: replay restores the screen, app gets the new size
    t2 = FakeTerminal(["attach", "work"], rows=20, cols=70, env=ENV)
    check("reattach replays earlier output", t2.wait_for("hello-42"), t2.text())
    t2.send(b"tput cols\r")
    check("resize on reattach reaches the app (70 cols)", t2.wait_for("\n70"), t2.text())

    # 7. a full-screen TUI: alternate screen + modes survive a detach/reattach
    t2.send(b"printf '\\e[?1049h\\e[?2004h\\e[2J\\e[5;10HFULLSCREEN-TUI'; sleep 30\r")
    check("TUI draws in alternate screen", t2.wait_for("FULLSCREEN-TUI"), t2.text())
    t2.send(b"\x1d")
    t2.pump(0.5)
    t2.close()
    t3 = FakeTerminal(["attach", "work"], rows=20, cols=70, env=ENV)
    t3.wait_for("FULLSCREEN-TUI", 5)
    lines = t3.screen.display
    check("alt-screen app restored on reattach", "FULLSCREEN-TUI" in lines[4] and "hello-42" not in t3.text(),
          t3.text())
    check("bracketed paste mode re-enabled for new client", b"\x1b[?2004h" in t3.raw, repr(bytes(t3.raw[:200])))
    t3.send(b"\x03")      # Ctrl-C reaches the app (raw mode), interrupts sleep
    t3.send(b"printf '\\e[?1049l\\e[?2004l'; exit 3\r")
    t3.pump(2)
    check("app exit is reported to the client", "session exited (status 3)" in t3.text(), t3.text())
    t3.close()

    # 8. the debug view saw both directions, annotated
    time.sleep(0.5)
    dbg.terminate()
    dbg_out.close()
    d = open(os.path.join(TMP, "debug.txt")).read()
    check("debug view shows input keys", "-> input to app" in d and "Enter" in d and "Ctrl-C" in d, d[-2000:])
    check("debug view shows output with decoded sequences",
          "<- app output" in d and "set +alt screen" in d and "'hello-42'" in d, d[-2000:])
    check("debug view shows attach/resize events", '"event": "attach"' in d and '"event": "resize"' in d, d[:1500])

    # 9. the recording replays through decode
    casts = os.listdir(os.path.join(TMP, "casts"))
    r = subprocess.run([sys.executable, MINIREX, "decode", "--no-color", os.path.join(TMP, "casts", casts[0])],
                       capture_output=True, text=True)
    check("recorded .cast decodes", "hello-42" in r.stdout and "-> input to app" in r.stdout, r.stdout[-800:])

    mr("ls", env=ENV)
    mr("daemon", "--stop", "--force", env=ENV)

    # 10. a daemon started where signals are ignored (under nohup, as a shell's background job)
    # doesn't pass that on: ignored signals survive exec, and a session that ignores SIGHUP
    # can't be ended by `minirex kill`. Python also ignores SIGPIPE, which makes `cmd | head` noisy.
    tmp2 = tempfile.mkdtemp(prefix="mrx-sig-")
    env2 = dict(ENV, MINIREX_DIR=tmp2)
    probe = os.path.join(tmp2, "sigign.txt")

    def like_nohup():
        for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGQUIT):
            signal.signal(sig, signal.SIG_IGN)
    r = subprocess.run([sys.executable, MINIREX, "new", "probe", "-d", "--", "sh", "-c",
                        f"grep SigIgn /proc/$$/status > {probe}; sleep 30"],
                       capture_output=True, text=True, env=env2, timeout=20, preexec_fn=like_nohup)
    for _ in range(50):
        if os.path.exists(probe) and os.path.getsize(probe):
            break
        time.sleep(0.1)
    mask = open(probe).read().split()[-1] if os.path.exists(probe) else ""
    names = [signal.Signals(i).name for i in range(1, 32) if mask and int(mask, 16) >> (i - 1) & 1]
    check("sessions start with no ignored signals, whatever started the daemon", mask and not names,
          f"{r.stdout}{r.stderr} ignored: {names}")
    mr("kill", "probe", env=env2)
    for _ in range(30):
        if "probe" not in mr("ls", env=env2).stdout:
            break
        time.sleep(0.1)
    check("... so `minirex kill` ends them", "probe" not in mr("ls", env=env2).stdout, mr("ls", env=env2).stdout)
    mr("daemon", "--stop", "--force", env=env2)
    shutil.rmtree(tmp2, ignore_errors=True)

    print(f"\n{sum(passed)}/{len(passed)} passed")
    shutil.rmtree(TMP, ignore_errors=True)
    sys.exit(0 if all(passed) else 1)


if __name__ == "__main__":
    main()

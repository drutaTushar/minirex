#!/usr/bin/env python3
"""
minirex: a tiny Rex-style terminal session daemon, for learning.

    client (your terminal)  --frames over unix socket or `ssh -T host minirex bridge`-->
    daemon (owns the PTY master)  --raw bytes-->  application PTY (slave)  -->  app (bash, claude, ...)

There is exactly ONE terminal emulator in the path: the real terminal you attach
from (Ghostty, iTerm2, kitty, ...). The daemon never interprets the screen; it
only tees raw bytes, like Rex (and unlike tmux, which emulates a terminal itself).

Commands
    minirex daemon [--foreground]          start the daemon (auto-started by `new`)
    minirex daemon --stop|--restart        stop it (and start the new version); --force if sessions run
    minirex new NAME [-d] [-- CMD ...]     create a session (default: $SHELL) and attach
    minirex attach NAME                    attach; Ctrl-] detaches
    minirex ls                             list sessions
    minirex kill NAME                      SIGHUP the session's process group
    minirex debug NAME [--history]         watch the raw byte streams, annotated
    minirex watch                          stream session + listening-port events (JSON lines)
    minirex decode [FILE]                  annotate raw bytes from a file/stdin or a .cast recording
    minirex bridge                         stdin/stdout <-> daemon socket (used over ssh)

    minirex copilot [--port 7777]          Claude Code in the browser, next to a live preview
    minirex app ls|add PATH [--code]|rm NAME   the apps copilot serves (--code: a repository)
    minirex preview                        live-preview server for a file-based app (run in its dir)
    minirex code [DIR]                     read-only code browser for a repository (a code app's tab)
    minirex assets                         where the helper files live (vite-copilot.mjs, viewer-kit/)

The session commands take --host USER@HOST to run against a remote daemon over SSH.
Python 3.10+ standard library only. Linux and macOS (port discovery and copilot: Linux).
Install: `uv tool install git+https://github.com/drutaTushar/minirex`; from a checkout,
`python3 -m minirex` works too.
"""

import argparse
import asyncio
import codecs
import errno
import fcntl
import json
import os
import pty
import shlex
import signal
import socket
import struct
import subprocess
import sys
import termios
import threading
import time
import tty

VERSION = "0.4.0"     # 0.2: session meta, `watch` op, listening-port discovery, env unset on `new`
                      # 0.3: a package with one `minirex` command (copilot, app, preview); no protocol change
                      # 0.4: code apps, `minirex code`, app services; no protocol change
PKG_DIR = os.path.dirname(os.path.abspath(__file__))
MAIN_PY = os.path.join(PKG_DIR, "__main__.py")     # how minirex starts itself (daemon, previews)
BASE_DIR = os.environ.get("MINIREX_DIR") or os.path.join(os.path.expanduser("~"), ".minirex")
SOCK_PATH = os.path.join(BASE_DIR, "daemon.sock")
LOG_PATH = os.path.join(BASE_DIR, "daemon.log")
CAST_DIR = os.path.join(BASE_DIR, "casts")

HISTORY_MAX = 512 * 1024          # raw output kept per session for replay on attach
CLIENT_BUFFER_MAX = 8 * 1024 * 1024
MAX_FRAME = 16 * 1024 * 1024
PORT_POLL = 1.0                   # seconds between listening-port scans while someone watches

# ---------------------------------------------------------------------------
# Wire protocol: [type:1 byte][length:4 bytes big-endian][payload]
# ---------------------------------------------------------------------------
T_REQ = 1      # c->s  JSON request, always the first frame
T_RESP = 2     # s->c  JSON response
T_IN = 3       # c->s  raw input bytes (keystrokes, paste, terminal replies)
T_OUT = 4      # s->c  raw output bytes from the application PTY
T_RESIZE = 5   # c->s  JSON {"rows":..,"cols":..}
T_EXIT = 6     # s->c  JSON {"status":..}
T_TAP_IN = 7   # s->c  (debug clients only) input bytes written to the PTY by anyone
T_DETACH = 8   # c->s  empty
T_INFO = 9     # s->c  JSON notices: for debug clients (resize, attach, detach) and
               #       watch clients (new, exit, ports)

HDR = struct.Struct("!BI")


def pack(t, data=b""):
    return HDR.pack(t, len(data)) + data


def jpack(t, obj):
    return pack(t, json.dumps(obj).encode())


async def read_frame(reader):
    hdr = await reader.readexactly(HDR.size)
    t, n = HDR.unpack(hdr)
    if n > MAX_FRAME:
        raise ValueError("frame too large")
    data = await reader.readexactly(n) if n else b""
    return t, data


# ---------------------------------------------------------------------------
# Terminal helpers
# ---------------------------------------------------------------------------
def get_winsize(fd):
    try:
        rows, cols, _, _ = struct.unpack("HHHH", fcntl.ioctl(fd, termios.TIOCGWINSZ, b"\0" * 8))
        if rows and cols:
            return rows, cols
    except OSError:
        pass
    return 24, 80


def set_winsize(fd, rows, cols):
    # On the PTY master this changes the slave's size; the kernel then sends
    # SIGWINCH to the foreground process group if the size actually changed.
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))


# ---------------------------------------------------------------------------
# Escape-sequence parser (shared by the daemon's mode tracker and the debug view)
# ---------------------------------------------------------------------------
class AnsiParser:
    """Incremental VT/xterm byte-stream tokenizer.

    feed(bytes) -> list of tokens:
      ("text", str)                      printable text (UTF-8 decoded)
      ("c0", int)                        C0 control byte: CR, LF, BS, BEL, TAB, ^C ...
      ("csi", prefix, params, inter, final)   ESC [ ...   e.g. ("csi","?","1049","","h")
      ("osc", str)                       ESC ] ... BEL|ST
      ("ss3", str)                       ESC O x  (app-mode arrows/F-keys on input)
      ("str", kind, str, total_len)      DCS (P), APC (_), PM (^), SOS (X)
      ("esc", str)                       other two-byte escapes: ESC 7, ESC =, ESC ( B ...
    """

    GROUND, ESC, ESC_INTER, CSI, OSC, OSC_ESC, STR, STR_ESC, SS3 = range(9)
    STR_KEEP = 240

    def __init__(self, direction="out"):
        self.direction = direction
        self.state = self.GROUND
        self.dec = codecs.getincrementaldecoder("utf-8")("replace")
        self.buf = bytearray()
        self.text = bytearray()
        self.str_kind = ""
        self.str_len = 0

    def _flush_text(self, out):
        if self.text:
            s = self.dec.decode(bytes(self.text))
            self.text.clear()
            if s:
                out.append(("text", s))

    def feed(self, data):
        out = []
        S = self
        for b in data:
            st = S.state
            if st == S.GROUND:
                if b == 0x1B:
                    S._flush_text(out)
                    S.state = S.ESC
                    S.buf.clear()
                elif b < 0x20 or b == 0x7F:
                    S._flush_text(out)
                    out.append(("c0", b))
                else:
                    S.text.append(b)
            elif st == S.ESC:
                if b == 0x5B:                      # [
                    S.state = S.CSI
                    S.buf.clear()
                elif b == 0x5D:                    # ]
                    S.state = S.OSC
                    S.buf.clear()
                elif b in (0x50, 0x5F, 0x5E, 0x58):   # P _ ^ X
                    S.state = S.STR
                    S.str_kind = chr(b)
                    S.str_len = 0
                    S.buf.clear()
                elif b == 0x4F:                    # O
                    S.state = S.SS3
                elif 0x20 <= b <= 0x2F:
                    S.buf = bytearray([b])
                    S.state = S.ESC_INTER
                elif b == 0x1B:
                    out.append(("esc", ""))        # a lone ESC (the Esc key on input)
                else:
                    out.append(("esc", chr(b)))
                    S.state = S.GROUND
            elif st == S.ESC_INTER:
                S.buf.append(b)
                if not (0x20 <= b <= 0x2F):
                    out.append(("esc", S.buf.decode("latin-1")))
                    S.state = S.GROUND
            elif st == S.CSI:
                if 0x40 <= b <= 0x7E:
                    raw = S.buf.decode("latin-1")
                    prefix = ""
                    if raw and raw[0] in "?<=>":
                        prefix, raw = raw[0], raw[1:]
                    inter = "".join(c for c in raw if " " <= c <= "/")
                    params = "".join(c for c in raw if not (" " <= c <= "/"))
                    out.append(("csi", prefix, params, inter, chr(b)))
                    S.state = S.GROUND
                elif b == 0x1B:
                    out.append(("esc", "[" + S.buf.decode("latin-1") + "<aborted>"))
                    S.state = S.ESC
                    S.buf.clear()
                else:
                    S.buf.append(b)
            elif st == S.OSC:
                if b == 0x07:
                    out.append(("osc", S.buf.decode("utf-8", "replace")))
                    S.state = S.GROUND
                elif b == 0x1B:
                    S.state = S.OSC_ESC
                else:
                    S.buf.append(b)
            elif st == S.OSC_ESC:
                if b == 0x5C:                      # ESC \ = ST
                    out.append(("osc", S.buf.decode("utf-8", "replace")))
                    S.state = S.GROUND
                else:
                    S.buf.extend(b"\x1b")
                    S.buf.append(b)
                    S.state = S.OSC
            elif st == S.STR:
                if b == 0x1B:
                    S.state = S.STR_ESC
                elif b == 0x07 and S.str_kind != "P":
                    out.append(("str", S.str_kind, S.buf.decode("latin-1"), S.str_len))
                    S.state = S.GROUND
                else:
                    S.str_len += 1
                    if len(S.buf) < S.STR_KEEP:
                        S.buf.append(b)
            elif st == S.STR_ESC:
                if b == 0x5C:
                    out.append(("str", S.str_kind, S.buf.decode("latin-1"), S.str_len))
                    S.state = S.GROUND
                else:
                    S.str_len += 2
                    S.state = S.STR
            elif st == S.SS3:
                out.append(("ss3", chr(b)))
                S.state = S.GROUND
        S._flush_text(out)
        # On input, an ESC with nothing after it in the same read is the Esc key.
        if self.direction == "in" and S.state == S.ESC:
            out.append(("esc", ""))
            S.state = S.GROUND
        return out


DEC_MODES = {
    1: "app cursor keys (DECCKM)", 3: "132 columns", 5: "reverse video", 6: "origin mode",
    7: "autowrap", 12: "cursor blink", 25: "cursor visible", 47: "alt screen (legacy)",
    1000: "mouse: clicks", 1002: "mouse: drag", 1003: "mouse: all motion", 1004: "focus in/out events",
    1005: "mouse: UTF-8 coords", 1006: "mouse: SGR coords", 1007: "alt-scroll", 1015: "mouse: urxvt coords",
    1047: "alt screen", 1048: "save cursor", 1049: "alt screen + save cursor",
    2004: "bracketed paste", 2026: "synchronized output", 2027: "grapheme clusters",
    2031: "colour-scheme updates", 9001: "win32 input mode",
}

CSI_OUT_NAMES = {
    "A": "cursor up", "B": "cursor down", "C": "cursor right", "D": "cursor left",
    "E": "cursor next line", "F": "cursor prev line", "G": "cursor to column", "H": "cursor to row;col",
    "f": "cursor to row;col", "J": "erase display", "K": "erase line", "L": "insert lines",
    "M": "delete lines", "P": "delete chars", "@": "insert chars", "X": "erase chars",
    "S": "scroll up", "T": "scroll down", "d": "cursor to row", "r": "set scroll region",
    "s": "save cursor", "c": "device attributes query", "n": "device status report",
    "t": "window op", "b": "repeat last char", "g": "tab clear", "Z": "back tab",
}

ED_ARGS = {"": "below cursor", "0": "below cursor", "1": "above cursor", "2": "whole screen", "3": "scrollback"}
EL_ARGS = {"": "to end", "0": "to end", "1": "to start", "2": "whole line"}

SGR_NAMES = {
    0: "reset", 1: "bold", 2: "dim", 3: "italic", 4: "underline", 5: "blink", 7: "reverse",
    8: "hidden", 9: "strike", 21: "double underline", 22: "normal weight", 23: "no italic",
    24: "no underline", 25: "no blink", 27: "no reverse", 28: "visible", 29: "no strike",
    39: "default fg", 49: "default bg", 53: "overline", 55: "no overline", 59: "default underline colour",
}
BASIC = ["black", "red", "green", "yellow", "blue", "magenta", "cyan", "white"]

KEY_TILDE = {"1": "Home", "2": "Insert", "3": "Delete", "4": "End", "5": "PageUp", "6": "PageDown",
             "7": "Home", "8": "End", "11": "F1", "12": "F2", "13": "F3", "14": "F4", "15": "F5",
             "17": "F6", "18": "F7", "19": "F8", "20": "F9", "21": "F10", "23": "F11", "24": "F12",
             "200": "paste start", "201": "paste end"}
ARROWS = {"A": "Up", "B": "Down", "C": "Right", "D": "Left", "H": "Home", "F": "End",
          "P": "F1", "Q": "F2", "R": "F3", "S": "F4"}


def _mods(n):
    try:
        m = int(n) - 1
    except ValueError:
        return ""
    names = [(1, "Shift"), (2, "Alt"), (4, "Ctrl"), (8, "Super")]
    return "+".join(nm for bit, nm in names if m & bit)


def describe_sgr(params):
    ps = params.split(";") if params else ["0"]
    out, i = [], 0
    while i < len(ps):
        p = ps[i]
        head = p.split(":")[0]
        try:
            n = int(head or "0")
        except ValueError:
            out.append(p)
            i += 1
            continue
        if n in (38, 48, 58):
            which = {38: "fg", 48: "bg", 58: "underline colour"}[n]
            if ":" in p:
                sub = p.split(":")
                if len(sub) >= 5 and sub[1] == "2":
                    rgb = sub[-3:]
                    out.append(f"{which} #{int(rgb[0] or 0):02x}{int(rgb[1] or 0):02x}{int(rgb[2] or 0):02x}")
                elif len(sub) >= 3 and sub[1] == "5":
                    out.append(f"{which} colour {sub[2]}")
                else:
                    out.append(p)
                i += 1
            elif i + 1 < len(ps) and ps[i + 1] == "2" and i + 4 < len(ps):
                r, g, b = (int(x or 0) for x in ps[i + 2:i + 5])
                out.append(f"{which} #{r:02x}{g:02x}{b:02x}")
                i += 5
            elif i + 1 < len(ps) and ps[i + 1] == "5" and i + 2 < len(ps):
                out.append(f"{which} colour {ps[i + 2]}")
                i += 3
            else:
                out.append(p)
                i += 1
            continue
        if 30 <= n <= 37:
            out.append(f"fg {BASIC[n - 30]}")
        elif 40 <= n <= 47:
            out.append(f"bg {BASIC[n - 40]}")
        elif 90 <= n <= 97:
            out.append(f"fg bright {BASIC[n - 90]}")
        elif 100 <= n <= 107:
            out.append(f"bg bright {BASIC[n - 100]}")
        elif n == 4 and ":" in p:
            out.append({"4:0": "no underline", "4:1": "underline", "4:2": "double underline",
                        "4:3": "curly underline", "4:4": "dotted underline",
                        "4:5": "dashed underline"}.get(p, p))
        else:
            out.append(SGR_NAMES.get(n, str(n)))
        i += 1
    return ", ".join(out)


def describe_osc(body):
    num, _, rest = body.partition(";")
    short = rest if len(rest) <= 60 else rest[:57] + "..."
    names = {
        "0": "set icon+window title", "1": "set icon title", "2": "set window title",
        "4": "palette colour", "7": "current directory", "8": "hyperlink",
        "9": "notification / progress", "10": "foreground colour", "11": "background colour",
        "12": "cursor colour", "52": "clipboard", "99": "notification (kitty)",
        "104": "reset palette", "110": "reset fg", "111": "reset bg", "112": "reset cursor colour",
        "133": "shell prompt mark", "633": "shell integration (VS Code)", "777": "notification (rxvt)",
        "1337": "iTerm2 extension",
    }
    name = names.get(num, "OSC " + num)
    if rest == "?":
        return f"{name}: query"
    if num == "8":
        return "hyperlink end" if rest.endswith(";") or rest == ";" else f"hyperlink -> {rest.split(';', 1)[-1][:60]}"
    if num == "52":
        return "clipboard write (base64)" if rest.split(";")[-1] not in ("?", "") else "clipboard query"
    return f'{name}: "{short}"' if rest else name


def describe(tok, direction):
    """Return (label, kind) for a token; kind picks the colour in the debug view."""
    kind = tok[0]
    if kind == "text":
        return tok[1], "text"
    if kind == "c0":
        b = tok[1]
        if direction == "in":
            special = {0x0D: "Enter", 0x09: "Tab", 0x7F: "Backspace", 0x08: "Ctrl-H/Backspace",
                       0x03: "Ctrl-C", 0x04: "Ctrl-D", 0x1A: "Ctrl-Z", 0x0A: "Ctrl-J/LF", 0x00: "Ctrl-Space"}
            if b in special:
                return special[b], "key"
            return f"Ctrl-{chr(b + 0x40)}", "key"
        names = {0x0D: "CR", 0x0A: "LF", 0x08: "BS", 0x07: "BEL", 0x09: "TAB", 0x00: "NUL",
                 0x0E: "SO", 0x0F: "SI", 0x7F: "DEL", 0x0B: "VT", 0x0C: "FF"}
        return names.get(b, f"^{chr(b + 0x40)}"), "c0"
    if kind == "csi":
        _, prefix, params, inter, final = tok
        seq = f"CSI {prefix}{params}{inter}{final}"
        if direction == "in":
            first = params.split(";")[0]
            mod = _mods(params.split(";")[1]) if ";" in params else ""
            if prefix == "<" and final in "Mm":
                p = params.split(";")
                if len(p) == 3:
                    btn = int(p[0]) if p[0].isdigit() else 0
                    what = "wheel" if btn & 64 else ("drag" if btn & 32 else ("press" if final == "M" else "release"))
                    return f"{seq} | mouse {what} b{btn & 3} at col {p[1]} row {p[2]}", "key"
            if final in ARROWS and not prefix:
                return f"{seq} | {(mod + '+') if mod else ''}{ARROWS[final]}", "key"
            if final == "~" and first in KEY_TILDE:
                return f"{seq} | {(mod + '+') if mod else ''}{KEY_TILDE[first]}", "key"
            if final == "u" and not prefix:
                code = first.split(":")[0]
                ch = chr(int(code)) if code.isdigit() and int(code) >= 32 else f"code {code}"
                special = {"13": "Enter", "27": "Esc", "9": "Tab", "127": "Backspace"}
                ch = special.get(code, ch)
                return f"{seq} | kitty key {(mod + '+') if mod else ''}{ch}", "key"
            if final in "IO" and not params:
                return f"{seq} | focus {'in' if final == 'I' else 'out'}", "key"
            if final == "R":
                return f"{seq} | reply: cursor at row;col {params}", "reply"
            if final == "c":
                return f"{seq} | reply: device attributes", "reply"
            if final == "y" and inter == "$":
                return f"{seq} | reply: mode {params} status", "reply"
            if final == "u" and prefix == "?":
                return f"{seq} | reply: kitty keyboard flags {params}", "reply"
            if final == "n":
                return f"{seq} | reply: status", "reply"
            return seq, "csi"
        if prefix == "?" and final in "hl":
            on = final == "h"
            parts = []
            for p in params.split(";"):
                if p.isdigit():
                    parts.append(f"{'+' if on else '-'}{DEC_MODES.get(int(p), 'mode ' + p)}")
            return f"{seq} | {'set' if on else 'reset'} {', '.join(parts)}", "mode"
        if prefix == "?" and final == "p" and inter == "$":
            return f"{seq} | query mode {params}", "query"
        if final == "m" and not prefix:
            return f"{seq} | {describe_sgr(params)}", "sgr"
        if final == "J":
            return f"{seq} | erase {ED_ARGS.get(params, params)}", "csi"
        if final == "K":
            return f"{seq} | erase line {EL_ARGS.get(params, params)}", "csi"
        if final == "u":
            if prefix == ">":
                return f"{seq} | push kitty keyboard flags {params}", "mode"
            if prefix == "<":
                return f"{seq} | pop kitty keyboard flags", "mode"
            if prefix == "?":
                return f"{seq} | query kitty keyboard flags", "query"
            if prefix == "=":
                return f"{seq} | set kitty keyboard flags", "mode"
            return f"{seq} | restore cursor", "csi"
        if final == "q" and inter == " ":
            return f"{seq} | cursor shape {params}", "csi"
        if final == "q" and prefix == ">":
            return f"{seq} | query terminal version (XTVERSION)", "query"
        if final == "c":
            return f"{seq} | {'secondary ' if prefix == '>' else ''}device attributes query", "query"
        if final == "n" and params == "6":
            return f"{seq} | query cursor position", "query"
        if final == "t" and params.startswith(("14", "16", "18")):
            return f"{seq} | query window size", "query"
        name = CSI_OUT_NAMES.get(final)
        if name:
            return f"{seq} | {name} {params}".rstrip(), "csi"
        return seq, "csi"
    if kind == "osc":
        return f"OSC {tok[1][:40]}{'...' if len(tok[1]) > 40 else ''} | {describe_osc(tok[1])}", "osc"
    if kind == "ss3":
        name = ARROWS.get(tok[1], "")
        return f"SS3 {tok[1]}" + (f" | {name} (app mode)" if name else ""), "key" if direction == "in" else "csi"
    if kind == "str":
        _, k, body, total = tok
        what = {"P": "DCS", "_": "APC", "^": "PM", "X": "SOS"}[k]
        note = ""
        if k == "_" and body.startswith("G"):
            note = " | kitty graphics"
        elif k == "P" and body.startswith("+q"):
            note = " | XTGETTCAP query"
        elif k == "P" and body.startswith(">|"):
            note = " | reply: terminal version " + body[2:]
        elif k == "P" and body.startswith(("1+r", "0+r")):
            note = " | reply: termcap"
        return f"{what} ({total} bytes) {body[:50]!r}{note}", "osc"
    if kind == "esc":
        s = tok[1]
        if s == "" and direction == "in":
            return "Esc", "key"
        names = {"7": "save cursor", "8": "restore cursor", "=": "keypad app mode", ">": "keypad normal mode",
                 "c": "full reset (RIS)", "M": "reverse index", "D": "index", "E": "next line",
                 "(B": "charset ASCII", "(0": "charset line-drawing", "\\": "string terminator"}
        if direction == "in" and len(s) == 1 and s not in "[]O":
            return f"ESC {s} | Alt+{s}", "key"
        return f"ESC {s}" + (f" | {names[s]}" if s in names else ""), "csi"
    return repr(tok), "csi"


# ---------------------------------------------------------------------------
# Listening-port discovery (Linux /proc). A session "owns" every TCP port that a
# process in its tree listens on: the app itself, or anything it started, e.g. a
# dev server Claude launched. Clients like copilot use this to find servers to show.
# ---------------------------------------------------------------------------
def _proc_addr(hexaddr):
    raw = bytes.fromhex(hexaddr)
    if len(raw) == 4:
        return socket.inet_ntop(socket.AF_INET, raw[::-1])
    raw = b"".join(raw[i:i + 4][::-1] for i in range(0, 16, 4))
    return socket.inet_ntop(socket.AF_INET6, raw)


def _cmdline(pid):
    try:
        with open(f"/proc/{pid}/cmdline", "rb") as f:
            return f.read().replace(b"\0", b" ").decode("utf-8", "replace").strip()[:200]
    except OSError:
        return ""


def scan_ports(roots):
    """roots: {session name: pid}. Returns {session name: [{port, host, pid, cmd}, ...]}.
    Blocking; the daemon runs it in a worker thread."""
    if not os.path.isdir("/proc/net"):
        return {}                         # not Linux: no discovery (macOS would need lsof)
    listening = {}                        # socket inode -> (port, address)
    for name in ("tcp", "tcp6"):
        try:
            with open(f"/proc/net/{name}") as f:
                lines = f.read().splitlines()[1:]
        except OSError:
            continue
        for line in lines:
            p = line.split()
            if len(p) > 9 and p[3] == "0A":                 # 0A = TCP_LISTEN
                addr, port = p[1].rsplit(":", 1)
                listening[p[9]] = (int(port, 16), _proc_addr(addr))
    children = {}
    for d in os.listdir("/proc"):
        if d.isdigit():
            try:
                with open(f"/proc/{d}/stat", "rb") as f:
                    st = f.read()
                ppid = int(st[st.rfind(b")") + 2:].split()[1])   # comm may contain spaces/parens
            except (OSError, ValueError, IndexError):
                continue
            children.setdefault(ppid, []).append(int(d))
    out = {}
    for name, root in roots.items():
        found, stack, seen = {}, [root], set()
        while stack:
            pid = stack.pop()
            if pid in seen:
                continue
            seen.add(pid)
            stack.extend(children.get(pid, ()))
            try:
                fds = os.listdir(f"/proc/{pid}/fd")
            except OSError:
                continue
            for fd in fds:
                try:
                    link = os.readlink(f"/proc/{pid}/fd/{fd}")
                except OSError:
                    continue
                if link.startswith("socket:[") and link[8:-1] in listening:
                    port, addr = listening[link[8:-1]]
                    if port not in found:
                        host = {"0.0.0.0": "127.0.0.1", "::": "::1"}.get(addr, addr)
                        found[port] = {"port": port, "host": host, "pid": pid, "cmd": _cmdline(pid)}
        out[name] = sorted(found.values(), key=lambda x: x["port"])
    return out


# ---------------------------------------------------------------------------
# Daemon
# ---------------------------------------------------------------------------
REPLAY_MODES = [1049, 1047, 47, 1, 1000, 1002, 1003, 1006, 1004, 2004]


class ModeTracker:
    """Watches the output stream for DEC private modes so a new client can be put
    into the same terminal state (alt screen, mouse, bracketed paste...) before replay."""

    def __init__(self):
        self.parser = AnsiParser("out")
        self.modes = {}
        self.title = ""
        self.kitty_kbd = 0      # depth of kitty keyboard-protocol flag pushes (CSI > n u)

    def feed(self, data):
        alt_changed = None
        for tok in self.parser.feed(data):
            if tok[0] == "csi" and tok[1] == "?" and tok[4] in "hl":
                on = tok[4] == "h"
                for p in tok[2].split(";"):
                    if p.isdigit():
                        self.modes[int(p)] = on
                        if int(p) in (47, 1047, 1049):
                            alt_changed = on
            elif tok[0] == "csi" and tok[4] == "u" and tok[1] in "><":
                self.kitty_kbd = self.kitty_kbd + 1 if tok[1] == ">" else 0
            elif tok[0] == "osc":
                num, _, rest = tok[1].partition(";")
                if num in ("0", "2"):
                    self.title = rest[:120]
        return alt_changed

    def preamble(self):
        out = []
        for m in REPLAY_MODES:
            if self.modes.get(m):
                out.append(f"\x1b[?{m}h")
        if self.modes.get(25) is False:
            out.append("\x1b[?25l")
        return "".join(out).encode()

    def reset_sequence(self):
        """What a client sends its own terminal on detach: undo only what the app turned on."""
        out = ["\x1b[0m"]
        if self.in_alt:
            out.append("\x1b[?1049l")
        for m in (1000, 1002, 1003, 1006, 1004, 2004, 1):
            if self.modes.get(m):
                out.append(f"\x1b[?{m}l")
        if self.modes.get(25) is False:
            out.append("\x1b[?25h")
        if self.kitty_kbd:
            out.append(f"\x1b[<{self.kitty_kbd}u")
        return ("".join(out) + "\r\n").encode()

    @property
    def in_alt(self):
        return any(self.modes.get(m) for m in (47, 1047, 1049))


class Conn:
    def __init__(self, reader, writer, mode):
        self.reader, self.writer, self.mode = reader, writer, mode
        self.rows, self.cols = 24, 80
        self.closed = False
        self.id = f"c{id(self) % 100000}"

    def send(self, t, data=b""):
        if self.closed:
            return
        try:
            if self.writer.transport.get_write_buffer_size() > CLIENT_BUFFER_MAX:
                self.close()    # slow client: drop it rather than stall the PTY
                return
            self.writer.write(pack(t, data))
        except Exception:
            self.close()

    def close(self):
        if not self.closed:
            self.closed = True
            try:
                self.writer.close()
            except Exception:
                pass


class Session:
    def __init__(self, daemon, name, argv, cwd, env, rows, cols, record, meta=None):
        self.daemon, self.name, self.argv = daemon, name, argv
        self.cwd, self.env = cwd, env
        self.meta = meta or {}    # opaque JSON a client attaches (copilot: app, role, conversation id)
        self.ports = []           # listening TCP ports in this session's process tree
        self.rows, self.cols = rows, cols
        self.clients = set()
        self.driver = None
        self.history = bytearray()
        self.alt_mark = None
        self.modes = ModeTracker()
        self.outq = bytearray()
        self.writing = False
        self.created = time.time()
        self.exit_status = None
        self.pid = self.fd = None
        self.cast = None
        if record:
            os.makedirs(CAST_DIR, exist_ok=True)
            path = os.path.join(CAST_DIR, f"{name}-{int(self.created)}.cast")
            self.cast = open(path, "w", encoding="utf-8")
            self.cast_path = path
            self.cast.write(json.dumps({"version": 2, "width": cols, "height": rows,
                                        "timestamp": int(self.created), "env": {"TERM": env.get("TERM", "")},
                                        "command": " ".join(argv)}) + "\n")
            self.cast_dec = {"o": codecs.getincrementaldecoder("utf-8")("replace"),
                             "i": codecs.getincrementaldecoder("utf-8")("replace")}

    # -- process ------------------------------------------------------------
    def start(self):
        rows, cols = self.rows, self.cols
        pid, fd = pty.fork()     # fork + setsid + make the PTY slave the controlling tty on fds 0,1,2
        if pid == 0:             # child
            # Start the program with default signal handling, as a terminal would. Ignored signals
            # survive exec: Python ignores SIGPIPE and SIGXFSZ (`cmd | head` would print "Broken
            # pipe"), and a daemon started under nohup or as a background job ignores SIGHUP or
            # SIGINT (`minirex kill` would do nothing).
            for sig in signal.valid_signals():
                try:
                    if signal.getsignal(sig) == signal.SIG_IGN:
                        signal.signal(sig, signal.SIG_DFL)
                except (OSError, ValueError):
                    pass
            signal.pthread_sigmask(signal.SIG_SETMASK, ())
            try:
                set_winsize(0, rows, cols)
                os.chdir(self.cwd)
            except OSError:
                pass
            try:
                os.execvpe(self.argv[0], self.argv, self.env)
            except OSError as e:
                os.write(2, f"minirex: cannot run {self.argv[0]}: {e}\r\n".encode())
                os._exit(127)
        self.pid, self.fd = pid, fd
        os.set_blocking(fd, False)
        asyncio.get_running_loop().add_reader(fd, self._on_readable)

    def _on_readable(self):
        try:
            data = os.read(self.fd, 65536)
        except BlockingIOError:
            return
        except OSError:          # EIO: the slave side was closed (app exited)
            data = b""
        if not data:
            self._close_pty()
            return
        start = len(self.history)
        alt = self.modes.feed(data)
        self.history += data
        if alt is True:
            self.alt_mark = start
        elif alt is False:
            self.alt_mark = None
        if len(self.history) > HISTORY_MAX:
            cut = len(self.history) - HISTORY_MAX // 2
            nl = self.history.find(b"\n", cut)
            cut = nl + 1 if nl != -1 else cut
            del self.history[:cut]
            self.alt_mark = None if self.alt_mark is None or self.alt_mark < cut else self.alt_mark - cut
        self._record("o", data)
        for c in list(self.clients):
            c.send(T_OUT, data)       # tee the raw bytes, unparsed, to every client

    def _close_pty(self):
        loop = asyncio.get_running_loop()
        if self.fd is None:
            return
        try:
            loop.remove_reader(self.fd)
            if self.writing:
                loop.remove_writer(self.fd)
        except Exception:
            pass
        try:
            os.close(self.fd)
        except OSError:
            pass
        self.fd = None
        loop.create_task(self._reap())

    async def _reap(self):
        for _ in range(200):
            try:
                pid, status = os.waitpid(self.pid, os.WNOHANG)
            except ChildProcessError:
                pid, status = self.pid, 0
            if pid:
                self.exit_status = os.waitstatus_to_exitcode(status) if hasattr(os, "waitstatus_to_exitcode") else status
                break
            await asyncio.sleep(0.05)
        self._finish()

    def _finish(self):
        for c in list(self.clients):
            c.send(T_EXIT, json.dumps({"status": self.exit_status}).encode())
        if self.cast:
            self.cast.close()
            self.cast = None
        self.daemon.sessions.pop(self.name, None)
        self.daemon.notify_watchers({"event": "exit", "session": self.name, "status": self.exit_status})
        log(f"session {self.name} exited ({self.exit_status})")

    # -- input / size -------------------------------------------------------
    def write_input(self, data, src):
        if self.fd is None:
            return
        if src is not self.driver and src.mode == "rw":
            self.driver = src
            self.resize(src.rows, src.cols)
        self.outq += data
        self._flush()
        self._record("i", data)
        for c in list(self.clients):
            if c.mode == "debug":
                c.send(T_TAP_IN, data)

    def _flush(self):
        loop = asyncio.get_running_loop()
        while self.outq and self.fd is not None:
            try:
                n = os.write(self.fd, self.outq[:65536])
            except BlockingIOError:
                n = 0
            except OSError:
                self.outq.clear()
                break
            if n == 0:
                if not self.writing:
                    loop.add_writer(self.fd, self._flush)
                    self.writing = True
                return
            del self.outq[:n]
        if self.writing and self.fd is not None:
            loop.remove_writer(self.fd)
        self.writing = False

    def resize(self, rows, cols):
        if self.fd is None or (rows, cols) == (self.rows, self.cols):
            return
        self.rows, self.cols = rows, cols
        set_winsize(self.fd, rows, cols)
        if self.cast:
            self._cast_event("r", f"{cols}x{rows}")
        self.notify_debug({"event": "resize", "rows": rows, "cols": cols})

    def nudge_redraw(self):
        """Ask the app to repaint: send SIGWINCH to the PTY's foreground process group."""
        if self.fd is None:
            return
        try:
            pgrp = os.tcgetpgrp(self.fd)
            os.killpg(pgrp, signal.SIGWINCH)
        except OSError:
            try:
                os.kill(self.pid, signal.SIGWINCH)
            except OSError:
                pass

    def notify_debug(self, obj):
        for c in self.clients:
            if c.mode == "debug":
                c.send(T_INFO, json.dumps(obj).encode())

    # -- attach -------------------------------------------------------------
    def snapshot(self):
        """Bytes that bring a fresh terminal close to the app's current screen."""
        out = bytearray(b"\x1b[0m\x1b[H\x1b[2J")
        out += self.modes.preamble()
        if self.modes.in_alt and self.alt_mark is not None:
            out += self.history[self.alt_mark:]
        else:
            out += self.history
        return bytes(out)

    # -- recording ----------------------------------------------------------
    def _record(self, kind, data):
        if self.cast:
            self._cast_event(kind, self.cast_dec[kind].decode(data))

    def _cast_event(self, kind, text):
        if text and self.cast:
            self.cast.write(json.dumps([round(time.time() - self.created, 6), kind, text]) + "\n")
            self.cast.flush()

    def info(self):
        return {"name": self.name, "pid": self.pid, "cmd": self.argv, "rows": self.rows, "cols": self.cols,
                "clients": sum(1 for c in self.clients if c.mode == "rw"),
                "watchers": sum(1 for c in self.clients if c.mode == "debug"),
                "title": self.modes.title, "alt_screen": self.modes.in_alt,
                "created": self.created, "cast": getattr(self, "cast_path", None),
                "cwd": self.cwd, "meta": self.meta, "ports": self.ports}


class Daemon:
    def __init__(self):
        self.sessions = {}
        self.watchers = set()     # `watch` clients: get new/exit/ports events for every session

    def notify_watchers(self, obj):
        for c in list(self.watchers):
            c.send(T_INFO, json.dumps(obj).encode())

    async def refresh_ports(self):
        roots = {n: s.pid for n, s in self.sessions.items() if s.pid and s.fd is not None}
        if not roots:
            return
        try:
            found = await asyncio.get_running_loop().run_in_executor(None, scan_ports, roots)
        except Exception as e:      # discovery is best-effort; never take the daemon down
            log(f"port scan failed: {e!r}")
            return
        for name, ports in found.items():
            s = self.sessions.get(name)
            if s is not None and ports != s.ports:
                s.ports = ports
                self.notify_watchers({"event": "ports", "session": name, "ports": ports})

    async def poll_ports(self):
        while True:
            await asyncio.sleep(PORT_POLL)
            if self.watchers:
                await self.refresh_ports()

    async def handle(self, reader, writer):
        conn = None
        try:
            t, data = await read_frame(reader)
            if t != T_REQ:
                return
            req = json.loads(data)
            op = req.get("op")
            if op == "ping":
                writer.write(jpack(T_RESP, {"ok": True, "version": VERSION, "pid": os.getpid()}))
            elif op == "ls":
                await self.refresh_ports()
                writer.write(jpack(T_RESP, {"ok": True, "sessions": [s.info() for s in self.sessions.values()]}))
            elif op == "watch":
                conn = Conn(reader, writer, "watch")
                await self.refresh_ports()
                writer.write(jpack(T_RESP, {"ok": True, "sessions": [s.info() for s in self.sessions.values()]}))
                self.watchers.add(conn)
                try:
                    while not conn.closed:
                        await read_frame(reader)     # nothing expected; returns when the client goes
                finally:
                    self.watchers.discard(conn)
            elif op == "kill":
                s = self.sessions.get(req.get("name"))
                if not s:
                    writer.write(jpack(T_RESP, {"ok": False, "error": "no such session"}))
                else:
                    try:
                        os.killpg(os.getpgid(s.pid), signal.SIGHUP)
                    except OSError:
                        pass
                    writer.write(jpack(T_RESP, {"ok": True}))
            elif op == "new":
                name = req.get("name") or f"s{len(self.sessions) + 1}"
                if name in self.sessions:
                    writer.write(jpack(T_RESP, {"ok": False, "error": f"session {name} exists"}))
                else:
                    env = dict(os.environ)
                    env.pop("MINIREX_SESSION", None)
                    for k in req.get("unset") or []:     # e.g. markers of the shell that started the daemon
                        env.pop(str(k), None)
                    env.update(req.get("env") or {})
                    env["MINIREX_SESSION"] = name
                    argv = req.get("argv") or [env.get("SHELL", "/bin/sh")]
                    meta = req.get("meta") if isinstance(req.get("meta"), dict) else {}
                    s = Session(self, name, argv, req.get("cwd") or os.path.expanduser("~"), env,
                                int(req.get("rows", 24)), int(req.get("cols", 80)), bool(req.get("record")),
                                meta)
                    s.start()
                    self.sessions[name] = s
                    log(f"session {name} started: pid {s.pid} {argv}")
                    writer.write(jpack(T_RESP, {"ok": True, "session": s.info()}))
                    self.notify_watchers({"event": "new", "session": s.info()})
            elif op in ("attach", "debug"):
                s = self.sessions.get(req.get("name"))
                if not s:
                    writer.write(jpack(T_RESP, {"ok": False, "error": "no such session"}))
                else:
                    conn = Conn(reader, writer, "rw" if op == "attach" else "debug")
                    await self.attached(s, conn, req)
            else:
                writer.write(jpack(T_RESP, {"ok": False, "error": f"unknown op {op!r}"}))
            await writer.drain()
        except (asyncio.IncompleteReadError, ConnectionError, ValueError, json.JSONDecodeError):
            pass
        finally:
            try:
                writer.close()
            except Exception:
                pass

    async def attached(self, s, conn, req):
        conn.rows, conn.cols = int(req.get("rows", s.rows)), int(req.get("cols", s.cols))
        conn.writer.write(jpack(T_RESP, {"ok": True, "session": s.info()}))
        if conn.mode == "rw":
            conn.writer.write(pack(T_OUT, s.snapshot()))
            s.clients.add(conn)
            s.driver = conn
            if (conn.rows, conn.cols) != (s.rows, s.cols):
                s.resize(conn.rows, conn.cols)   # kernel sends SIGWINCH -> app repaints
            else:
                s.nudge_redraw()
        else:
            if req.get("history"):
                conn.writer.write(pack(T_OUT, bytes(s.history)))
            s.clients.add(conn)
        s.notify_debug({"event": "attach", "client": conn.id, "mode": conn.mode,
                        "rows": conn.rows, "cols": conn.cols})
        try:
            while not conn.closed:
                t, data = await read_frame(conn.reader)
                if t == T_IN and conn.mode == "rw":
                    s.write_input(data, conn)
                elif t == T_RESIZE:
                    sz = json.loads(data)
                    conn.rows, conn.cols = int(sz["rows"]), int(sz["cols"])
                    if conn is s.driver:
                        s.resize(conn.rows, conn.cols)
                elif t == T_DETACH:
                    break
        except (asyncio.IncompleteReadError, ConnectionError):
            pass
        finally:
            s.clients.discard(conn)
            if s.driver is conn:
                s.driver = next((c for c in s.clients if c.mode == "rw"), None)
                if s.driver:
                    s.resize(s.driver.rows, s.driver.cols)
            s.notify_debug({"event": "detach", "client": conn.id})
            conn.close()


def log(msg):
    sys.stderr.write(time.strftime("%H:%M:%S ") + msg + "\n")
    sys.stderr.flush()


async def run_daemon():
    os.makedirs(BASE_DIR, mode=0o700, exist_ok=True)
    os.chmod(BASE_DIR, 0o700)
    if os.path.exists(SOCK_PATH):
        if daemon_alive():
            print("minirex: daemon already running", file=sys.stderr)
            return
        os.unlink(SOCK_PATH)
    d = Daemon()
    old = os.umask(0o077)
    server = await asyncio.start_unix_server(d.handle, path=SOCK_PATH)
    os.umask(old)
    poller = asyncio.get_running_loop().create_task(d.poll_ports())
    log(f"minirex daemon {VERSION} listening on {SOCK_PATH} (pid {os.getpid()})")
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(sig, stop.set)
    async with server:
        await stop.wait()
    poller.cancel()
    for s in list(d.sessions.values()):
        try:
            os.killpg(os.getpgid(s.pid), signal.SIGHUP)
        except OSError:
            pass
    try:
        os.unlink(SOCK_PATH)
    except OSError:
        pass


def daemon_alive():
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        s.settimeout(1)
        s.connect(SOCK_PATH)
        s.sendall(jpack(T_REQ, {"op": "ping"}))
        hdr = s.recv(HDR.size)
        return len(hdr) == HDR.size
    except OSError:
        return False
    finally:
        s.close()


def ensure_daemon():
    if daemon_alive():
        return
    os.makedirs(BASE_DIR, mode=0o700, exist_ok=True)
    logf = open(LOG_PATH, "ab")
    subprocess.Popen([sys.executable, MAIN_PY, "daemon", "--foreground"],
                     stdin=subprocess.DEVNULL, stdout=logf, stderr=logf, start_new_session=True,
                     close_fds=True)
    for _ in range(100):
        if daemon_alive():
            return
        time.sleep(0.05)
    sys.exit("minirex: daemon did not start; see " + LOG_PATH)


def daemon_request(req, timeout=2):
    """One request and its response over the local socket; None if no daemon answers."""
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        s.settimeout(timeout)
        s.connect(SOCK_PATH)
        s.sendall(jpack(T_REQ, req))
        buf = b""
        while len(buf) < HDR.size:
            chunk = s.recv(65536)
            if not chunk:
                return None
            buf += chunk
        t, n = HDR.unpack(buf[:HDR.size])
        body = buf[HDR.size:]
        while len(body) < n:
            chunk = s.recv(n - len(body))
            if not chunk:
                return None
            body += chunk
        return json.loads(body[:n]) if t == T_RESP else None
    except (OSError, ValueError):
        return None
    finally:
        s.close()


def version_tuple(v):
    return tuple(int(x) for x in str(v).split("-")[0].split(".")[:3] if x.isdigit())


def stop_daemon(force=False):
    """Stop the local daemon. Its sessions end with it, so refuse when any run, unless forced."""
    info = daemon_request({"op": "ping"})
    if not info:
        print("minirex: no daemon running")
        return
    pid, version = info.get("pid"), info.get("version", "?")
    sessions = (daemon_request({"op": "ls"}) or {}).get("sessions", [])
    if sessions and not force:
        names = ", ".join(s.get("name", "?") for s in sessions)
        sys.exit(f"minirex: the daemon ({version}, pid {pid}) has {len(sessions)} running session(s): {names}\n"
                 f"  Stopping it ends them all (copilot conversations can be resumed afterwards).\n"
                 f"  Run again with --force to go ahead.")
    if not isinstance(pid, int):
        sys.exit(f"minirex: the daemon ({version}) doesn't report its pid; stop it yourself")
    os.kill(pid, signal.SIGTERM)
    for _ in range(100):
        if not daemon_alive():
            break
        time.sleep(0.05)
    else:
        sys.exit(f"minirex: daemon pid {pid} is still running")
    ended = f", ending {len(sessions)} session(s)" if sessions else ""
    print(f"stopped the minirex daemon {version} (pid {pid}){ended}")


# ---------------------------------------------------------------------------
# Transport: local unix socket, or `ssh -T host <remote-cmd> bridge`
# ---------------------------------------------------------------------------
class Transport:
    def __init__(self, reader, writer, proc=None):
        self.reader, self.writer, self.proc = reader, writer, proc

    async def request(self, obj):
        self.writer.write(jpack(T_REQ, obj))
        await self.writer.drain()
        t, data = await read_frame(self.reader)
        if t != T_RESP:
            raise RuntimeError("protocol error")
        return json.loads(data)

    def close(self):
        try:
            self.writer.close()
        except Exception:
            pass
        if self.proc and self.proc.returncode is None:
            try:
                self.proc.terminate()
            except ProcessLookupError:
                pass


async def connect(args):
    if args.host:
        cmd = ["ssh", "-T", "-o", "ServerAliveInterval=15", args.host] + shlex.split(args.remote_cmd) + ["bridge"]
        proc = await asyncio.create_subprocess_exec(*cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        return Transport(proc.stdout, proc.stdin, proc)
    ensure_daemon()
    reader, writer = await asyncio.open_unix_connection(SOCK_PATH)
    return Transport(reader, writer)


def run_bridge():
    """Splice stdin/stdout (an ssh channel with no PTY) to the daemon socket."""
    ensure_daemon()
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.connect(SOCK_PATH)
    in_fd, out_fd = sys.stdin.fileno(), sys.stdout.fileno()

    def up():
        try:
            while True:
                chunk = os.read(in_fd, 65536)
                if not chunk:
                    break
                s.sendall(chunk)
        except OSError:
            pass
        try:
            s.shutdown(socket.SHUT_WR)
        except OSError:
            pass

    threading.Thread(target=up, daemon=True).start()
    try:
        while True:
            chunk = s.recv(65536)
            if not chunk:
                break
            view = memoryview(chunk)
            while view:
                view = view[os.write(out_fd, view):]
    except OSError:
        pass


# ---------------------------------------------------------------------------
# Client: attach
# ---------------------------------------------------------------------------
DETACH_KEYS = (b"\x1d", b"\x1b[93;5u")   # Ctrl-]  (plain, and as the kitty keyboard protocol sends it)


async def attach(args, name, new_req=None):
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        sys.exit("minirex: attach needs a terminal")
    tr = await connect(args)
    rows, cols = get_winsize(sys.stdout.fileno())
    if new_req:
        new_req.update(rows=rows, cols=cols)
        resp = await tr.request(new_req)
        if not resp.get("ok"):
            sys.exit("minirex: " + resp.get("error", "error"))
        tr.close()
        tr = await connect(args)
    resp = await tr.request({"op": "attach", "name": name, "rows": rows, "cols": cols})
    if not resp.get("ok"):
        sys.exit("minirex: " + resp.get("error", "error"))

    loop = asyncio.get_running_loop()
    in_fd, out_fd = sys.stdin.fileno(), sys.stdout.fileno()
    saved = termios.tcgetattr(in_fd)
    tty.setraw(in_fd)            # no echo, no line editing, no ^C->SIGINT: every byte goes to the app
    done = asyncio.Event()
    reason = ["detached"]
    seen = ModeTracker()         # follows the modes the app sets, to undo them on detach

    def on_stdin():
        try:
            data = os.read(in_fd, 65536)
        except OSError:
            data = b""
        if not data:
            done.set()
            return
        for key in DETACH_KEYS:
            i = data.find(key)
            if i != -1:
                if i:
                    tr.writer.write(pack(T_IN, data[:i]))
                tr.writer.write(pack(T_DETACH))
                done.set()
                return
        tr.writer.write(pack(T_IN, data))

    def on_winch():
        r, c = get_winsize(out_fd)
        tr.writer.write(jpack(T_RESIZE, {"rows": r, "cols": c}))

    async def pump():
        try:
            while True:
                t, data = await read_frame(tr.reader)
                if t == T_OUT:
                    seen.feed(data)
                    view = memoryview(data)
                    while view:
                        try:
                            n = os.write(out_fd, view)
                            view = view[n:]
                        except BlockingIOError:
                            await asyncio.sleep(0.005)
                elif t == T_EXIT:
                    reason[0] = f"session exited (status {json.loads(data).get('status')})"
                    break
        except (asyncio.IncompleteReadError, ConnectionError):
            reason[0] = "connection lost"
        done.set()

    loop.add_reader(in_fd, on_stdin)
    loop.add_signal_handler(signal.SIGWINCH, on_winch)
    task = loop.create_task(pump())
    try:
        await done.wait()
        try:
            await asyncio.wait_for(tr.writer.drain(), 1)
        except Exception:
            pass
    finally:
        loop.remove_reader(in_fd)
        loop.remove_signal_handler(signal.SIGWINCH)
        task.cancel()
        termios.tcsetattr(in_fd, termios.TCSAFLUSH, saved)
        os.write(out_fd, seen.reset_sequence())
        tr.close()
    print(f"[minirex: {reason[0]}: {name}]")


# ---------------------------------------------------------------------------
# Debug view
# ---------------------------------------------------------------------------
COLORS = {"text": "", "c0": "33", "key": "32", "csi": "36", "sgr": "34", "mode": "35;1",
          "osc": "35", "query": "31;1", "reply": "32;1", "info": "90"}


class Printer:
    def __init__(self, color, fmt, width):
        self.color, self.fmt, self.width = color, fmt, width
        self.parsers = {"out": AnsiParser("out"), "in": AnsiParser("in")}

    def paint(self, kind, s):
        code = COLORS.get(kind, "")
        return f"\x1b[{code}m{s}\x1b[0m" if self.color and code else s

    def header(self, direction, n):
        stamp = time.strftime("%H:%M:%S") + f".{int(time.time() * 1000) % 1000:03d}"
        arrow = "<- app output" if direction == "out" else "-> input to app"
        return self.paint("info", f"{stamp} {arrow} ({n} bytes)")

    def event(self, direction, data):
        lines = [self.header(direction, len(data))]
        if self.fmt == "hex":
            for i in range(0, len(data), 16):
                chunk = data[i:i + 16]
                hx = " ".join(f"{b:02x}" for b in chunk)
                asc = "".join(chr(b) if 32 <= b < 127 else "." for b in chunk)
                lines.append(f"  {i:06x}  {hx:<47}  {asc}")
        elif self.fmt == "raw":
            lines.append("  " + repr(data))
        else:
            for tok in self.parsers[direction].feed(data):
                label, kind = describe(tok, direction)
                if kind == "text":
                    shown = label.replace("\x1b", "\\e")
                    lines.append("  " + self.paint("text", repr(shown)))
                else:
                    lines.append("  " + self.paint(kind, label))
        print("\n".join(lines), flush=True)

    def info(self, obj):
        print(self.paint("info", f"-- {json.dumps(obj)}"), flush=True)


async def debug_view(args, name):
    tr = await connect(args)
    resp = await tr.request({"op": "debug", "name": name, "history": args.history})
    if not resp.get("ok"):
        sys.exit("minirex: " + resp.get("error", "error"))
    info = resp["session"]
    pr = Printer(not args.no_color and sys.stdout.isatty(), args.format, 100)
    print(pr.paint("info", f"-- watching {name}: {' '.join(info['cmd'])}  {info['cols']}x{info['rows']}  "
                           f"(Ctrl-C to stop; this view is read-only)"), flush=True)
    try:
        while True:
            t, data = await read_frame(tr.reader)
            if t == T_OUT and not args.input_only:
                pr.event("out", data)
            elif t == T_TAP_IN and not args.output_only:
                pr.event("in", data)
            elif t == T_INFO:
                pr.info(json.loads(data))
            elif t == T_EXIT:
                pr.info({"event": "exit", **json.loads(data)})
                break
    except (asyncio.IncompleteReadError, ConnectionError):
        pass
    finally:
        tr.close()


def decode_cmd(args):
    pr = Printer(not args.no_color and sys.stdout.isatty(), args.format, 100)
    raw = open(args.file, "rb").read() if args.file and args.file != "-" else sys.stdin.buffer.read()
    first = raw.split(b"\n", 1)[0]
    if first.startswith(b"{") and b'"version"' in first:           # asciinema v2 recording
        for line in raw.splitlines()[1:]:
            if not line.strip():
                continue
            t, kind, text = json.loads(line)
            if kind in ("o", "i"):
                pr.event("out" if kind == "o" else "in", text.encode())
            elif kind == "r":
                pr.info({"t": t, "event": "resize", "size": text})
    else:
        pr.event("out", raw)


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------
LOCAL_COMMANDS = ("copilot", "app", "preview", "code", "assets")


def run_local_command(cmd, argv):
    """copilot, app, preview, code, assets: local tools with their own options."""
    if cmd == "copilot":
        from . import copilot
        return copilot.main(argv)
    if cmd == "app":
        from . import apps
        return apps.main(argv)
    if cmd == "preview":
        argparse.ArgumentParser(prog="minirex preview", description=(
            "Live-preview server for a file-based copilot app. Run it in the app's directory: it serves "
            "viewer/ and the artifact files that app.json names, on $PORT (0 = any free port). In app.json: "
            '"preview": ["minirex", "preview"].')).parse_args(argv)
        if not os.path.isfile("app.json"):
            sys.exit("minirex preview: no app.json here; run it in an app directory")
        from . import preview_server
        return preview_server.main()
    if cmd == "code":
        ap = argparse.ArgumentParser(prog="minirex code", description=(
            "Read-only code browser for a repository, in the browser (Monaco). It shows what git doesn't "
            "ignore, the changes since the last commit, and searches with git grep. Copilot runs it as the "
            "\"code\" tab of a code app (minirex app add REPO --code)."))
        ap.add_argument("dir", nargs="?", default=".", help="the directory to browse (default: here)")
        ap.add_argument("--port", type=int, default=int(os.environ.get("PORT") or 0),
                        help="port on 127.0.0.1 (default: $PORT, or 0 = any free port)")
        args = ap.parse_args(argv)
        from . import codeview
        return codeview.main(args.dir, args.port)
    if cmd == "assets":
        argparse.ArgumentParser(prog="minirex assets", description=(
            "Print the directory holding the files apps may copy or use: vite-copilot.mjs (the Vite plugin), "
            "viewer-kit/kit.js, preview_server.py. Example: cp \"$(minirex assets)/vite-copilot.mjs\" .")).parse_args(argv)
        print(PKG_DIR)
        return None


def main(argv=None):
    argv = sys.argv[1:] if argv is None else list(argv)
    if argv and argv[0] in LOCAL_COMMANDS:
        return run_local_command(argv[0], argv[1:])
    ap = argparse.ArgumentParser(prog="minirex", description="Tiny Rex-style terminal session daemon, and copilot.")
    ap.add_argument("--version", action="version", version=f"minirex {VERSION}")
    ap.add_argument("--host", help="run against the daemon on USER@HOST over ssh")
    ap.add_argument("--remote-cmd", default=os.environ.get("MINIREX_REMOTE", "minirex"),
                    help="how to run minirex on the remote host (default: minirex)")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("daemon", help="start the daemon (or --stop / --restart it)")
    p.add_argument("--foreground", action="store_true")
    p.add_argument("--stop", action="store_true", help="stop the daemon; its sessions end")
    p.add_argument("--restart", action="store_true", help="stop it and start this version")
    p.add_argument("--force", action="store_true", help="stop even if sessions are running")
    sub.add_parser("bridge", help="stdin/stdout <-> daemon socket (used over ssh)")
    sub.add_parser("ls", help="list sessions")
    sub.add_parser("watch", help="stream session and listening-port events as JSON lines")
    p = sub.add_parser("kill", help="SIGHUP a session's process group")
    p.add_argument("name")
    p = sub.add_parser("attach", help="attach to a session; Ctrl-] detaches")
    p.add_argument("name")
    p = sub.add_parser("new", help="create a session (default: $SHELL) and attach")
    p.add_argument("name")
    p.add_argument("-d", "--detached", action="store_true", help="create without attaching")
    p.add_argument("--cwd")
    p.add_argument("-e", "--env", action="append", default=[], metavar="KEY=VALUE")
    p.add_argument("--record", action="store_true", help="record input and output to an asciinema .cast file")
    p.add_argument("argv", nargs="*", help="command to run, after --  (default: $SHELL)")
    p = sub.add_parser("debug", help="watch a session's raw byte streams, annotated")
    p.add_argument("name")
    p.add_argument("--history", action="store_true", help="first dump the output history the daemon holds")
    p.add_argument("--format", choices=["pretty", "raw", "hex"], default="pretty")
    p.add_argument("--output-only", action="store_true")
    p.add_argument("--input-only", action="store_true")
    p.add_argument("--no-color", action="store_true")
    sub.add_parser("copilot", help="Claude Code in the browser, next to a live preview (minirex copilot -h)")
    sub.add_parser("app", help="the apps copilot serves: ls, add PATH [--code], rm NAME")
    sub.add_parser("preview", help="live-preview server for a file-based app; run it in the app directory")
    sub.add_parser("code", help="read-only code browser for a repository (minirex code [DIR])")
    sub.add_parser("assets", help="print where the helper files live (vite-copilot.mjs, viewer-kit/)")
    p = sub.add_parser("decode", help="annotate raw bytes from a file, stdin or a .cast recording")
    p.add_argument("file", nargs="?")
    p.add_argument("--format", choices=["pretty", "raw", "hex"], default="pretty")
    p.add_argument("--no-color", action="store_true")
    argv = sys.argv[1:]
    child_argv = []
    if "--" in argv:                       # everything after -- is the app's command line
        i = argv.index("--")
        argv, child_argv = argv[:i], argv[i + 1:]
    args = ap.parse_args(argv)
    if args.cmd == "new":
        args.argv = (args.argv or []) + child_argv

    if args.cmd in LOCAL_COMMANDS:
        sys.exit(f"minirex: `{args.cmd}` runs on this machine; put it first, without --host")
    if args.cmd == "daemon":
        if args.foreground:
            asyncio.run(run_daemon())
            return
        if args.stop or args.restart:
            stop_daemon(force=args.force)
            if args.stop:
                return
        ensure_daemon()
        info = daemon_request({"op": "ping"}) or {}
        print(f"minirex daemon {info.get('version', '?')} running (pid {info.get('pid', '?')}, {SOCK_PATH})")
        if version_tuple(info.get("version", "0")) < version_tuple(VERSION):
            print(f"  it is older than this minirex ({VERSION}); `minirex daemon --restart` upgrades it "
                  f"(its sessions end)")
        return
    if args.cmd == "bridge":
        run_bridge()
        return
    if args.cmd == "decode":
        decode_cmd(args)
        return

    async def go():
        if args.cmd == "ls":
            tr = await connect(args)
            resp = await tr.request({"op": "ls"})
            tr.close()
            rows = resp.get("sessions", [])
            if not rows:
                print("no sessions")
            for s in rows:
                title = f'  "{s["title"]}"' if s["title"] else ""
                ports = "  ports " + ",".join(str(p["port"]) for p in s["ports"]) if s.get("ports") else ""
                print(f'{s["name"]:<12} pid {s["pid"]:<7} {s["cols"]}x{s["rows"]:<4} '
                      f'{s["clients"]} attached, {s["watchers"]} watching  {" ".join(s["cmd"])}{title}{ports}')
        elif args.cmd == "watch":
            tr = await connect(args)
            resp = await tr.request({"op": "watch"})
            print(json.dumps({"event": "sessions", "sessions": resp.get("sessions", [])}), flush=True)
            try:
                while True:
                    t, data = await read_frame(tr.reader)
                    if t == T_INFO:
                        print(data.decode(), flush=True)
            except (asyncio.IncompleteReadError, ConnectionError):
                pass
            finally:
                tr.close()
        elif args.cmd == "kill":
            tr = await connect(args)
            resp = await tr.request({"op": "kill", "name": args.name})
            tr.close()
            if not resp.get("ok"):
                sys.exit("minirex: " + resp.get("error", "error"))
        elif args.cmd == "attach":
            await attach(args, args.name)
        elif args.cmd == "new":
            argv = args.argv
            env = {k: os.environ[k] for k in ("TERM", "COLORTERM", "LANG", "LC_ALL", "TERM_PROGRAM")
                   if k in os.environ}
            env.update(dict(kv.split("=", 1) for kv in args.env))
            req = {"op": "new", "name": args.name, "argv": argv or None, "env": env,
                   "cwd": args.cwd or (None if args.host else os.getcwd()), "record": args.record}
            if args.detached:
                rows, cols = get_winsize(sys.stdout.fileno())
                req.update(rows=rows, cols=cols)
                tr = await connect(args)
                resp = await tr.request(req)
                tr.close()
                if not resp.get("ok"):
                    sys.exit("minirex: " + resp.get("error", "error"))
                print(f"created {args.name} (pid {resp['session']['pid']})")
            else:
                await attach(args, args.name, new_req=req)
        elif args.cmd == "debug":
            await debug_view(args, args.name)

    try:
        asyncio.run(go())
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    sys.exit("run minirex as `minirex` (installed) or `python3 -m minirex` (from a checkout)")

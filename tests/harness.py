"""Test harness: runs `minirex attach` inside a PTY and renders what it prints
with pyte, the way a real terminal emulator would."""
import os
import pty
import select
import struct
import fcntl
import termios
import shlex
import time
import subprocess
import sys

import pyte

HERE = os.path.dirname(os.path.abspath(__file__))
MINIREX = os.path.join(HERE, "..", "minirex", "__main__.py")   # minirex, run from the checkout
# MINIREX_CMD runs another build instead, e.g. MINIREX_CMD=/path/to/go-built/minirex
MINIREX_CMD = shlex.split(os.environ["MINIREX_CMD"]) if os.environ.get("MINIREX_CMD") else [sys.executable, MINIREX]


class FakeTerminal:
    def __init__(self, args, rows=30, cols=100, env=None):
        self.screen = pyte.Screen(cols, rows)
        self.stream = pyte.ByteStream(self.screen)
        self.raw = bytearray()
        pid, fd = pty.fork()
        if pid == 0:
            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
            os.execvpe(MINIREX_CMD[0], MINIREX_CMD + args, env or os.environ)
        self.pid, self.fd = pid, fd

    def pump(self, seconds=0.5):
        end = time.time() + seconds
        while time.time() < end:
            r, _, _ = select.select([self.fd], [], [], 0.05)
            if r:
                try:
                    data = os.read(self.fd, 65536)
                except OSError:
                    return False
                if not data:
                    return False
                self.raw += data
                self.stream.feed(data)
        return True

    def wait_for(self, text, timeout=10):
        end = time.time() + timeout
        while time.time() < end:
            if text in self.text():
                return True
            if not self.pump(0.1):
                break
        return text in self.text()

    def send(self, data):
        os.write(self.fd, data)

    def text(self):
        return "\n".join(self.screen.display)

    def close(self):
        try:
            os.kill(self.pid, 9)
        except OSError:
            pass
        try:
            os.waitpid(self.pid, 0)
        except OSError:
            pass


def mr(*args, env=None):
    return subprocess.run([*MINIREX_CMD, *args], capture_output=True, text=True, env=env, timeout=20)

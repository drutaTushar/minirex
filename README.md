# minirex

A tiny Rex-style terminal session daemon, written to learn how Rex, tmux and herdr work under the hood. One Python file, standard library only.

```
 your terminal (Ghostty, iTerm2, kitty…)        <- the ONLY terminal emulator in the path
        │  raw bytes both ways
 minirex attach   (raw mode, no parsing)
        │  framed protocol: unix socket, or `ssh -T host minirex bridge`
 minirex daemon   (owns the PTY master, tees raw bytes, keeps history)
        │  read()/write() on the PTY master
 application PTY  (kernel: /dev/pts/N, the slave side)
        │  stdin, stdout and stderr all point at it
 claude / bash / vim
```

Like Rex's diagram: **1 PTY pair, 1 intermediary process, 1 terminal-emulation layer.** tmux over SSH has three PTY pairs (local, sshd's, the app's) and two emulators (your terminal and tmux's server, which re-renders a grid).

## Usage

```sh
python3 minirex.py new work -- claude          # create + attach (default command: $SHELL)
#   Ctrl-]  detaches; the session keeps running
python3 minirex.py ls
python3 minirex.py attach work                 # replay + redraw at your current size
python3 minirex.py debug work                  # in another window: watch raw streams, annotated
python3 minirex.py debug work --format hex     # or raw bytes / hexdump
python3 minirex.py new build -d --record -- make   # detached, recorded to ~/.minirex/casts/*.cast
python3 minirex.py decode ~/.minirex/casts/build-*.cast
printf '\e[1;31mhi\e[0m' | python3 minirex.py decode
python3 minirex.py kill work
```

Remote, Rex-style (no PTY on the remote side except the app's):

```sh
scp minirex.py box:bin/minirex                 # anywhere on the remote PATH (Python 3.8+)
python3 minirex.py --host me@box new agent -- claude
python3 minirex.py --host me@box debug agent
```

`--host` runs `ssh -T me@box minirex bridge`. `-T` means sshd allocates no PTY; the bridge just splices the SSH channel to the remote daemon's socket. Use `--remote-cmd 'python3 ~/minirex.py'` if it isn't on the PATH.

## The protocol

Every message is `[type: 1 byte][length: 4 bytes][payload]`.

| Type | Direction | Payload |
|---|---|---|
| REQ | client → daemon | JSON: `{"op": "new"/"attach"/"debug"/"ls"/"kill", ...}` (always first) |
| RESP | daemon → client | JSON |
| IN | client → daemon | raw input bytes, written to the PTY master |
| OUT | daemon → client | raw output bytes read from the PTY master |
| RESIZE | client → daemon | `{"rows", "cols"}` → `TIOCSWINSZ` → kernel sends SIGWINCH |
| TAP_IN | daemon → debug clients | every input byte written to the PTY, from any client |
| INFO | daemon → debug clients | attach/detach/resize events |
| EXIT | daemon → client | `{"status"}` |

## What the daemon does on attach

1. Sends `RESP` with session info.
2. Sends one `OUT` "snapshot": clear screen, re-enable the DEC modes the app turned on (tracked by scanning output: alt screen, mouse, bracketed paste, focus events, app cursor keys, cursor visibility), then the raw output history (last 512 KB; for alt-screen apps, only what came after they entered the alt screen).
3. Resizes the PTY to the new client's size, or sends SIGWINCH to the PTY's foreground process group. Either way the app repaints itself correctly.

The most recently active read-write client "drives" the size, like tmux's `latest` policy.

## Limits, on purpose

- **Replay is approximate.** Rex sends a real screen snapshot because its server can emulate the terminal with libghostty. minirex replays bytes and relies on the app redrawing on SIGWINCH. Full-screen TUIs (Claude Code, vim, htop) repaint perfectly; plain shell scrollback is best-effort. To do it properly, feed the output into a headless emulator (libghostty, or `pyte` in Python) and serialize its grid on attach.
- **Terminal queries.** Apps ask the terminal questions (`CSI c`, `CSI ?u`, `CSI >0q`, `OSC 7501;?`); the terminal answers on the input stream. With no client attached nobody answers; with two attached, both do. Rex solves this with one authoritative input path.
- **Auth** is the unix socket's file permissions (0700 directory) locally, and SSH remotely.
- No windows, panes or splits. One session = one PTY.

## Tests

```sh
pip install pyte
python3 tests/test_minirex.py      # 17 end-to-end checks, using a PTY + pyte as a fake terminal
```

`tests/fake_anthropic.py` is a tiny stand-in for the Messages API, used to run Claude Code's TUI offline under minirex while recording its streams.

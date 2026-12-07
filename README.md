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
python3 minirex.py watch                       # JSON lines: sessions starting/exiting, ports they listen on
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
| REQ | client → daemon | JSON: `{"op": "new"/"attach"/"debug"/"watch"/"ls"/"kill", ...}` (always first) |
| RESP | daemon → client | JSON |
| IN | client → daemon | raw input bytes, written to the PTY master |
| OUT | daemon → client | raw output bytes read from the PTY master |
| RESIZE | client → daemon | `{"rows", "cols"}` → `TIOCSWINSZ` → kernel sends SIGWINCH |
| TAP_IN | daemon → debug clients | every input byte written to the PTY, from any client |
| INFO | daemon → debug / watch clients | debug: attach/detach/resize; watch: session new/exit, listening `ports` |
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
- No windows, panes or splits. One session = one PTY. (`copilot.py` puts several side by side in a browser.)

## Copilot mode: Claude on the left, the artifact on the right

```sh
python3 copilot.py                  # prints http://127.0.0.1:7777/?token=…  (open it once; a cookie keeps you in)
ssh -L 7777:localhost:7777 box      # remote box: run copilot there, browse from your laptop
```

```
 browser ── HTTP / WebSocket ──► copilot.py ── unix socket ──► minirex daemon ── PTY ──► claude
                                    │                               │ (owns every process)
                                    └── /proxy/<port>/ ── TCP ──► preview server, dev servers…
```

`copilot.py` is just another minirex client, like `minirex attach`, with a browser instead of a terminal. PTY bytes go to xterm.js untouched (binary WebSocket frames; JSON control in text frames), so xterm.js is still the only terminal emulator in the path. It needs no multiplexing from minirex: it runs next to the daemon, asks it which ports each session's processes listen on (the `watch` op), and splices bytes to them. HTTP, WebSocket, SSE: it doesn't care which.

**Apps** are directories under `apps/`, each with its own `CLAUDE.md`, so Claude works on that app's files only:

| App | Claude writes | The right pane |
|---|---|---|
| `mermaid` | `diagrams/*.mmd` | flowcharts, sequence, ER diagrams, mind maps… re-rendered live |
| `excalidraw` | `drawings/*.excalidraw` | an editable whiteboard; your edits are saved back |
| `slides` | `decks/*.md` (reveal.js Markdown) | the deck, jumping to the slide that changed; present, PDF |
| `charts` | `charts/*.vl.json` + `charts/data/*.csv` | Vega-Lite charts; field typos and load errors reported |
| `animate` | `animations/*.js` (anime.js scenes) | a player with a scrubber that keeps your place across edits |
| `landing` | a Vite site | the dev server **Claude starts itself** (`npm run dev`), found by port discovery |
| `picker` | — | a page served by the app's own **MCP server**: you pick items, Claude reads them with a tool |

```
apps/<name>/          app.json  CLAUDE.md  .claude/settings.json  <artifacts>/  viewer/
apps/preview_server.py        shared live preview: serves viewer/, the artifact files, status reports
apps/viewer-kit/kit.js        what every viewer shares (tabs, polling, follow edits, status); a viewer is a render function
apps/vite-copilot.mjs         Vite plugin: base path /proxy/<port>/, free port, compile errors to .preview/status.json
```

`app.json` names the agent (`claude`), an optional preview command and the artifact files, plus optionally `setup` (run once before Claude starts, e.g. `npm install` unless `node_modules` exists) and `empty` (what the right pane says before anything listens). Opening an app:

1. attaches to the app's running Claude session, or starts one with `claude --session-id <uuid>`. The browser only ever gets Claude, never a shell, and copilot only attaches to sessions it started itself;
2. starts the app's preview server, if it has one, as its own minirex session, on a port the OS picks (`PORT=0`); minirex's port discovery finds it and the right pane shows it. Servers Claude starts itself (a Vite dev server, say) show up the same way, as extra tabs.

**Apps with their own tools.** An app can ship an MCP server in its `.mcp.json`. Claude Code starts it as a child process and talks to it over stdio; the app decides what the tools are and explains them in its `CLAUDE.md`. In `apps/picker` that one Node process also runs the page (Vite), so the browser and Claude share state: the page talks to it over Vite's WebSocket, Claude through tools like `get_picked_items`. Copilot and minirex know nothing about the tools; minirex just sees a child of `claude` listening on a port.

**Your own apps.** An app can live in any project: link its directory into `apps/` (or point `--apps` at a folder of links). [docs/copilot-apps.md](docs/copilot-apps.md) is a step-by-step guide, written as instructions for a coding agent.

**Conversations.** Each conversation is its own minirex session, and Claude Code keeps every transcript under `~/.claude/projects/<app dir>/<uuid>.jsonl`. The home page and the conversation menu list them with Claude's titles; opening an old one runs `claude --resume <uuid>` in the app's directory. Conversation ids from URLs must be real UUIDs of that app's transcripts, so a URL can't smuggle in CLI flags.

**Closing the loop.** The viewers report whether each file rendered to `.preview/status.json`, with warnings (a slide that overflows, a chart field that isn't in the data) and context (the slide you're on, where you paused the animation, so "this slide" and "here" mean something). Each app's `CLAUDE.md` tells Claude to check it after an edit and fix what's wrong. The Vite plugin does the same for compile errors, without needing a browser. The Excalidraw canvas is editable: your edits are saved back to the file (Claude's instructions say to re-read before editing), and if Claude changes the file while you have unsaved edits you get to choose whose version wins.

**Security.** The copilot port can type into Claude, so: it listens on 127.0.0.1 by default; a token (from `~/.minirex/copilot.token`) is required, then kept in an HttpOnly cookie; WebSockets must come from copilot's own origin; the proxy only reaches ports that copilot's sessions listen on, never the `claude` process's own sockets, and strips copilot's cookie. Proxied apps are same-origin with copilot, so only run previews you trust.

**Limits.** Port discovery reads `/proc`, so Linux only. Viewers must use relative URLs (they're served under `/proxy/<port>/`); apps with absolute asset paths need a base-path setting, like `vite-copilot.mjs` does for Vite. The Vite apps need Node.js; copilot runs their `npm install` the first time you open them. Two browsers on one conversation share it like two `minirex attach` clients (latest active drives the size; both answer terminal queries). Copilot needs daemon 0.2+; it tells you if an older one is running.

## Tests

```sh
pip install pyte
python3 tests/test_minirex.py      # 17 end-to-end checks, using a PTY + pyte as a fake terminal
python3 tests/test_copilot.py      # 29 checks: auth, WebSocket relay, port discovery, proxy, conversations
python3 tests/test_apps.py         # 22 checks: preview server, first-run setup, Vite behind the proxy, the picker's MCP round trip
```

`tests/fake_anthropic.py` is a tiny stand-in for the Messages API, used to run Claude Code's TUI offline under minirex while recording its streams.

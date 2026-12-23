# <img src="minirex/web/icon.svg" alt="" width="36" align="top"> minirex

A tiny Rex-style terminal session daemon, written to learn how Rex, tmux and herdr work under the hood, and **copilot**, which puts Claude Code in a browser next to a live preview of what it's building. A small Python package, standard library only.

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

## Install

```sh
uv tool install git+https://github.com/drutaTushar/minirex     # or: pipx install git+https://github.com/drutaTushar/minirex
uv tool upgrade minirex                                         # later; then `minirex daemon --restart`
```

Python 3.10+, no dependencies. One install per machine serves every project: there is one daemon per user (`~/.minirex/`), and one copilot serves the apps of all your projects. Without installing, run it from a checkout: `python3 -m minirex …` in the checkout, or `python3 path/to/checkout/minirex …` from anywhere. To work on minirex itself, `uv tool install --editable .` makes `minirex` run your checkout.

## Usage

```sh
minirex new work -- claude          # create + attach (default command: $SHELL)
#   Ctrl-]  detaches; the session keeps running
minirex ls
minirex attach work                 # replay + redraw at your current size
minirex debug work                  # in another window: watch raw streams, annotated
minirex debug work --format hex     # or raw bytes / hexdump
minirex new build -d --record -- make   # detached, recorded to ~/.minirex/casts/*.cast
minirex decode ~/.minirex/casts/build-*.cast
printf '\e[1;31mhi\e[0m' | minirex decode
minirex watch                       # JSON lines: sessions starting/exiting, ports they listen on
minirex kill work
minirex daemon                      # any command starts the daemon; this shows its version and pid
minirex daemon --restart            # run the newly installed version; refuses while sessions run (--force ends them)
```

Remote, Rex-style (no PTY on the remote side except the app's):

```sh
minirex --host me@box new agent -- claude     # minirex installed on box too
minirex --host me@box debug agent
```

`--host` runs `ssh -T me@box minirex bridge`. `-T` means sshd allocates no PTY; the bridge just splices the SSH channel to the remote daemon's socket. Use `--remote-cmd 'python3 ~/minirex/minirex'` if minirex isn't installed there, only checked out.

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
- No windows, panes or splits. One session = one PTY. (`minirex copilot` puts two side by side in a browser.)

## Copilot mode: Claude on the left, the artifact on the right

```sh
minirex copilot                     # prints http://127.0.0.1:7777/?token=…  (open it once; a cookie keeps you in)
ssh -L 7777:localhost:7777 box      # remote box: run copilot there, browse from your laptop
```

```
 browser ── HTTP / WebSocket ──► minirex copilot ── unix socket ──► minirex daemon ── PTY ──► claude
                                    │                                    │ (owns every process)
                                    └── /proxy/<port>/ ── TCP ──► the app's services (preview, code
                                                                   browser, tkt), dev servers…
```

Copilot is just another minirex client, like `minirex attach`, with a browser instead of a terminal. PTY bytes go to xterm.js untouched (binary WebSocket frames; JSON control in text frames), so xterm.js is still the only terminal emulator in the path. It needs no multiplexing from minirex: it runs next to the daemon, asks it which ports each session's processes listen on (the `watch` op), and splices bytes to them. HTTP, WebSocket, SSE: it doesn't care which.

**Apps** are directories with an `app.json` and their own `CLAUDE.md`, so Claude works on that app's files only. They can live in any project; copilot serves the ones on its list:

```sh
minirex app add ~/work/orders/copilot --name orders   # one app (default name: the directory's)
minirex app add ~/work/minirex/apps                   # or a directory of apps
minirex app add ~/repos/shop --code                   # or a whole repository: a code app (below)
minirex app ls                                        # minirex app rm orders
```

The list lives in `~/.minirex/copilot.json` and is re-read on every page load, so no restart is needed. `minirex copilot --apps DIR` (repeatable) replaces it for one run. With no list yet, a checkout of minirex serves its example apps, in `apps/`:

| App | Claude writes | The right pane |
|---|---|---|
| `mermaid` | `diagrams/*.mmd` | flowcharts, sequence, ER diagrams, mind maps… re-rendered live |
| `excalidraw` | `drawings/*.excalidraw` | an editable whiteboard; your edits are saved back |
| `slides` | `decks/*.md` (reveal.js Markdown) | the deck, jumping to the slide that changed; present, PDF |
| `charts` | `charts/*.vl.json` + `charts/data/*.csv` | Vega-Lite charts; field typos and load errors reported |
| `animate` | `animations/*.js` (anime.js scenes) | a player with a scrubber that keeps your place across edits |
| `landing` | a Vite site | the dev server **Claude starts itself** (`npm run dev`), found by port discovery |
| `picker` | — | a page served by the app's own **MCP server**: you pick items, Claude reads them with a tool |
| `review` | `docs/*.md` (it edits them) | a doc-review page from the app's own **plugin**, a two-way channel: a comment reaches Claude without typing, and it answers in the comment's thread |

```
<app>/                        app.json  CLAUDE.md  .claude/settings.json  <artifacts>/  viewer/
minirex/preview_server.py     `minirex preview`: serves viewer/, the artifact files, status reports
minirex/viewer-kit/kit.js     what every viewer shares (tabs, polling, follow edits, status); a viewer is a render function
minirex/vite-copilot.mjs      Vite plugin: base path /proxy/<port>/, free port, compile errors to .preview/status.json
```

A file-based app says `"preview": ["minirex", "preview"]`; copilot runs that with its own minirex, installed or not, and the viewer loads the kit from `kit/kit.js`. A Vite app copies the plugin: `cp "$(minirex assets)/vite-copilot.mjs" .`.

`app.json` names the agent (`claude`), an optional preview command and the artifact files, plus optionally `services` (more servers, each a named tab: `[{"name": "tickets", "run": ["bin/tkt", "serve"], "if": "bin/tkt"}]`, where `if` means "only when this path exists"), `setup` (run once before Claude starts, e.g. `npm install` unless `node_modules` exists), `plugins` and `channels` (below) and `empty` (what the right pane says before anything listens). Opening an app:

1. attaches to the app's running Claude session, or starts one with `claude --session-id <uuid>`. The browser only ever gets Claude, never a shell, and copilot only attaches to sessions it started itself;
2. starts the app's services (the preview, then each of `services`) that aren't running, each as its own minirex session on a port the OS picks (`PORT=0`); minirex's port discovery finds them and the right pane shows them as tabs named after them. Servers Claude starts itself (a Vite dev server, say) show up the same way, as tabs named by port.

**Layout.** Drag the divider to resize the panes, or show one side only with **Claude | Both | App** in the top bar (or by dragging the divider into an edge); the choice is remembered per app. The hidden side keeps running and keeps its size: hiding Claude doesn't resize its terminal, which would make Claude redraw for a narrow width. While Claude is hidden, a dot on **Claude** pulses while it prints and turns solid once it has been quiet for a few seconds, rings the terminal bell, or exits: done, or waiting for you.

**Code apps.** `minirex app add REPO --code` turns a repository into an app without adding a file to it: Claude runs in the repository (with its own `CLAUDE.md`, skills and settings), and the right pane shows

- **code**: `minirex code`, a read-only code browser (Monaco, the editor inside VS Code, from a CDN). It has a file tree, the changes since the last commit with a diff against `HEAD`, search (`git grep`), and *Follow edits*, which opens each file as it changes on disk, as a diff. **Wrap** (Alt+Z) wraps long lines; it starts on for Markdown and plain text and off for code. Markdown opens rendered (markdown-it; **Source** shows the text), with code blocks in the editor's colours, task lists, links between files and to `file.py#L10-L20`, and Mermaid diagrams (Mermaid is loaded only for a file that has one). Its HTML goes through DOMPurify first: the page runs on copilot's origin, so a script in a repository's Markdown must not run there. **Copy path:lines** (or Ctrl+Alt+C) copies `src/app.py:40-52` for the selected lines (in rendered Markdown, the source lines of the selected paragraphs), to paste into Claude's prompt. It shows only what git doesn't ignore (so no `.env`), never leaves the repository, and has no write API;
- **tickets**, when the repository has [tkt](https://github.com/drutaTushar/tkt) (`bin/tkt`, or `tkt` on PATH and a `.tickets` directory): tkt's own board, from `tkt serve`, in its dark theme (`TKT_THEME=dark`, which an older tkt ignores) so it matches copilot. Claude's sessions get `TKT_ACTOR=claude-<conversation>`, so ticket changes say which conversation made them.

A code app is defined in minirex itself (`code_app()` in `minirex/apps.py`), so upgrading minirex updates every repository's copy. Only repositories you add show up; there is no default. `minirex code [DIR]` also runs on its own, outside copilot.

**Apps with their own tools.** An app can ship an MCP server in its `.mcp.json`. Claude Code starts it as a child process and talks to it over stdio; the app decides what the tools are and explains them in its `CLAUDE.md`. In `apps/picker` that one Node process also runs the page (Vite), so the browser and Claude share state: the page talks to it over Vite's WebSocket, Claude through tools like `get_picked_items`. Copilot and minirex know nothing about the tools; minirex just sees a child of `claude` listening on a port.

**Plugins and channels.** An app can also bring Claude Code plugins: `"plugins": ["plugin"]` lists plugin folders in the app, which load for the app's conversations only (`--plugin-dir`, nothing installed). `"channels": ["review"]` names those plugins whose MCP server is a [channel](https://code.claude.com/docs/en/channels): it pushes events into the conversation, so something done in the page starts Claude working with nothing typed in the terminal, and Claude answers through the plugin's tools. Copilot adds `--dangerously-load-development-channels plugin:review@inline`, because only Anthropic's allowlisted channel plugins work without it. Claude asks you to confirm that in the terminal whenever a conversation starts or resumes. These two keys don't name an agent: copilot spells them for whichever agent the app runs (only `claude`, for now). `apps/review` is the example. Select text in a doc and comment on it, and Claude gets `<channel source="plugin:review:review" kind="comment" comment_id="c3" file="docs/sample.md" lines="5-8">`, edits the doc, and calls `reply`. The page shows the answer in the thread and highlights what changed. The plugin's server accepts requests only for its own local address, so another web page can't send Claude prompts through it. Channels are a Claude Code research preview: they need a claude.ai or Console login, and on Team and Enterprise plans an admin must enable them.

**Your own apps.** Build the app inside its project and `minirex app add` it. [docs/copilot-apps.md](docs/copilot-apps.md) is a step-by-step guide, written as instructions for a coding agent.

**Conversations.** Each conversation is its own minirex session, and Claude Code keeps every transcript under `~/.claude/projects/<app dir>/<uuid>.jsonl`. The home page and the conversation menu list them with Claude's titles; opening an old one runs `claude --resume <uuid>` in the app's directory. Conversation ids from URLs must be real UUIDs of that app's transcripts, so a URL can't smuggle in CLI flags.

**Closing the loop.** The viewers report whether each file rendered to `.preview/status.json`, with warnings (a slide that overflows, a chart field that isn't in the data) and context (the slide you're on, where you paused the animation, so "this slide" and "here" mean something). Each app's `CLAUDE.md` tells Claude to check it after an edit and fix what's wrong. The Vite plugin does the same for compile errors, without needing a browser. The Excalidraw canvas is editable: your edits are saved back to the file (Claude's instructions say to re-read before editing), and if Claude changes the file while you have unsaved edits you get to choose whose version wins.

**Security.** The copilot port can type into Claude, so: it listens on 127.0.0.1 by default; a token (from `~/.minirex/copilot.token`) is required, then kept in an HttpOnly cookie; WebSockets, and proxied requests that carry an `Origin`, must come from copilot's own origin; the proxy only reaches ports that copilot's sessions listen on, never the `claude` process's own sockets, and strips copilot's cookie. Proxied apps are same-origin with copilot, so only run previews you trust.

**What a proxied server sees.** The request as if the browser had come to it directly: `Host: 127.0.0.1:<port>`, and `Origin: http://127.0.0.1:<port>` when the browser sent one, so local servers' own DNS-rebinding and cross-site checks (tkt's, Vite's) pass without flags. The public host goes in `X-Forwarded-Host`, the path prefix in `X-Forwarded-Prefix`. Responses: a `Location` pointing at the server comes back under `/proxy/<port>/`, and a page that refuses all framing (`X-Frame-Options: DENY`, `frame-ancestors 'none'`, as tkt's does) is allowed to be framed by its own origin, which behind the proxy is copilot's: that's how the right pane can show it. Other sites still can't frame it.

**Limits.** Port discovery reads `/proc`, so Linux only. Viewers must use relative URLs (they're served under `/proxy/<port>/`); apps with absolute asset paths need a base-path setting, like `vite-copilot.mjs` does for Vite. The Vite apps need Node.js; copilot runs their `npm install` the first time you open them. Two browsers on one conversation share it like two `minirex attach` clients (latest active drives the size; both answer terminal queries). Copilot needs daemon 0.2+; it tells you if an older one is running, and `minirex daemon --restart` replaces it.

## Layout

```
minirex/core.py            the daemon, the client and the `minirex` command
minirex/copilot.py         minirex copilot (web/copilot.html is its page)
minirex/apps.py            the app list: minirex app add|rm|ls, and what a code app is
minirex/preview_server.py  minirex preview, with viewer-kit/ and vite-copilot.mjs for apps
minirex/codeview.py        minirex code: the read-only code browser (web/code.html is its page)
apps/                      example apps (not part of the installed package)
docs/copilot-apps.md       how to build a copilot app in another project
```

## Tests

The tests run the checkout's code, with an isolated daemon and home directory.

```sh
pip install pyte
python3 tests/test_minirex.py      # 19 end-to-end checks, using a PTY + pyte as a fake terminal
python3 tests/test_copilot.py      # 31 checks: auth, WebSocket relay, port discovery, proxy, conversations
python3 tests/test_apps.py         # 42 checks: preview server, first-run setup, Vite behind the proxy, the picker's MCP round trip, plugins and the review channel
python3 tests/test_cli.py          # 29 checks: the minirex command, app list, daemon restart; installs the package with uv into temp dirs
python3 tests/test_code.py         # 36 checks: minirex code (git, ignore rules, confinement), --code apps, services, Host/Origin/framing
```

`tests/fake_anthropic.py` is a tiny stand-in for the Messages API, used to run Claude Code's TUI offline under minirex while recording its streams.

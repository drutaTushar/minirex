# Building a minirex copilot app

**For the coding agent building the app.** You are adding a *copilot app* to this project.
The person handing you this guide will say what the app does; this guide covers how it
plugs into minirex copilot. The reference apps are in
<https://github.com/drutaTushar/minirex/tree/main/apps>. Before you start, read the one
closest to the pattern you choose (section 4).

**Prerequisite:** minirex 0.4 or newer is installed on this machine, once for all projects:

```bash
uv tool install git+https://github.com/drutaTushar/minirex    # or pipx install …
minirex --version                                             # minirex 0.4.0 or newer
```

That gives one `minirex` command: `minirex copilot` (the web app), `minirex app` (which apps
it serves), `minirex preview` (the live-preview server for file-based apps), `minirex code`
(a read-only code browser) and `minirex assets` (where the helper files live). Nothing from
minirex is copied into this project, except the Vite plugin if you use Vite (section 8). If
`minirex` isn't installed, stop and ask; don't vendor minirex into the project.

**Maybe no app is needed.** For reading the project's code and tickets next to Claude,
`minirex app add <project> --code` already does it: Claude runs in the project, and the
right pane shows the code browser and, if the project has tkt, its board. Build an app when
the project needs a page of its own.

## 1. What a copilot app is

```
browser ──► copilot (one port, token auth) ─┬─ left pane:  Claude Code in a terminal
                                            └─ right pane: /proxy/<port>/ → a port your app listens on
```

Copilot runs **Claude Code** in your app's directory and shows it in the browser. Next to it,
the right pane shows whatever web page your app serves. The user talks to Claude. Claude
drives the app in three ways:

1. it **writes files** that your page renders;
2. it **starts servers** (a dev server, for example), which then appear in the right pane;
3. it **calls tools** from your app's own MCP server.

The user can also act in the page, for example by selecting, scrubbing or clicking. Your
app gets that back to Claude through a status file or an MCP tool, which Claude reads when
it next looks. Or, with a **channel**, the page pushes an event into the conversation and
Claude acts on it straight away. **Claude cannot see the
right pane.** Anything Claude needs to know about what rendered, failed, or what the user is
looking at must reach it as text.

Copilot and the minirex daemon run on the same machine as this project. Copilot finds your
app's port by itself, through minirex's port discovery. You never configure ports.

## 2. Ground rules

1. **Don't change minirex or copilot.** Everything you build lives in this project.
2. **The browser only ever gets Claude, never a shell.** That is copilot's security model.
   Don't add anything that runs arbitrary commands: no HTTP, WebSocket or MCP endpoint that
   takes a command line, and no terminal widget. `agent` in `app.json` is `claude`.
3. **Bind every server to `127.0.0.1`, never `0.0.0.0`.** Copilot is the only way in. It does
   the authentication, and on a VPS it sits behind a Cloudflare Tunnel and Access.
4. **Use relative URLs in pages** (`api/items`, `./app.js`, `new URL("ws", location.href)`),
   never root-relative ones (`/api/items`). The page is served at `/proxy/<port>/`. If a
   framework insists on absolute URLs, give it a base path (section 7).
5. **Every server must stay a descendant of Claude or of the preview command.** That is how
   minirex finds its port. No `nohup … &`, `setsid`, `disown`, `docker run -d`, `pm2` or
   systemd: a detached process is invisible.
6. **An MCP server writes nothing to stdout except protocol messages.** Logs go to stderr.
7. **App code is trusted code.** The page runs in an unsandboxed iframe on copilot's own
   origin. Never render untrusted HTML or scripts in it, and never call copilot's own
   endpoints (`/ws/…`, `/api/…`) from it. Talk only to your own server.

## 3. How copilot runs an app

**Registration.** An app is a directory with an `app.json`. Copilot serves the apps on its
list, which `minirex app` keeps in `~/.minirex/copilot.json`:

```bash
minirex app add copilot --name <name>     # from the project root; <name> = the app's name and URL
minirex app ls                            # what copilot serves; minirex app rm <name> removes it
```

The name appears in copilot's URL (`/app/<name>`). It must match `^[a-z0-9][a-z0-9_-]{0,40}$`
and must not be taken; use the project's name. The list is re-read on every request, so
copilot picks the app up without a restart. `minirex copilot --apps <dir>` serves only the
given app directories for one run, which is handy for testing. Claude runs in the app's real
directory, resolving symlinks.

**Opening the app** does this, in order:

1. **setup** (optional, from `app.json`), for example `npm install`. It runs once, while a
   marker path is missing, and the browser shows its progress.
2. **Claude**, started in the app directory as `claude --session-id <uuid>`, or
   `--resume <uuid>` for a past conversation. Each conversation is its own Claude process,
   and several can be live at once. Anything Claude starts, including your MCP server, can
   therefore run **in several copies at the same time**. Design for that (section 8).
3. **services** (optional, from `app.json`): the `preview`, then each of `services`, started
   once per app (not per conversation), each as its own session with `PORT=0` in its
   environment. One that isn't running is started again the next time the app is opened.

**The right pane** shows every TCP port listened on by a service's process tree or by any
descendant of Claude: servers Claude starts, and MCP servers. Claude's own sockets are
never shown. Each port is a tab: services first, in `app.json` order and named after them,
then the rest, named by port number. Before anything listens, the pane shows the `empty`
text.

**The proxy** at `/proxy/<port>/`:

- strips the prefix, so your server sees `/`, `/app.js`, `/ws`;
- sends `Host: 127.0.0.1:<port>`, and `Origin: http://127.0.0.1:<port>` when the browser
  sent an Origin, so a server that checks them (against DNS rebinding or cross-site
  requests) accepts the request without configuration. Copilot itself refuses requests
  whose Origin isn't its own;
- adds `X-Forwarded-Host` (copilot's public host) and `X-Forwarded-Prefix: /proxy/<port>`;
- uses one HTTP/1.1 request per connection (`Connection: close`);
- passes WebSocket upgrades through;
- rewrites `Location` headers to the prefixed path;
- lets copilot frame a page that refuses all framing (`X-Frame-Options: DENY` becomes
  `SAMEORIGIN`, `frame-ancestors 'none'` becomes `'self'`), since the pane is an iframe;
- strips copilot's own cookie.

Every response must *start* within 120 s, so don't long-poll; use a WebSocket to push.

**Conversations.** Copilot lists Claude's saved transcripts for the app directory. If the
app directory is the project root, the user's ordinary Claude Code conversations in this
project show up there too.

## 4. Choose a pattern

| Pattern | When | Reference |
|---|---|---|
| **A. Files and a viewer** | The thing being made is a text file (a diagram, deck, spec, config, dataset). Claude writes it; the page renders it live. | `apps/mermaid`, `apps/slides`, `apps/charts` |
| **B. A server Claude starts** | The thing being made *is* a web app or site, with its own dev server. | `apps/landing` |
| **C. The app's own MCP server** | The user does something in the page that Claude must read (picks, selections, form state), or Claude must drive the page beyond writing files. | `apps/picker` |
| **D. A channel plugin** | Something in the page should *start* Claude working, with nothing typed in the terminal (a review comment, a button), and Claude answers in the page. | `apps/review` |

Patterns combine. Prefer A wherever it works: files are versioned and diffable, and Claude
already knows how to edit them. Add C for the parts that are not files, such as "what is
selected" or "show the user this result".

## 5. Layout

The app directory is **where Claude starts**. Claude reads the `CLAUDE.md` there, and also
the `CLAUDE.md` files in parent directories. It reads `.claude/settings.json` and `.mcp.json`
from the app directory. Put the app in a subfolder of the project, so its instructions and
permissions don't leak into normal work on the project:

```
<project>/copilot/              ← the app directory (any folder name; `--name` sets the app name)
  app.json                      manifest (section 6)
  CLAUDE.md                     how Claude works in this app (section 9)
  .claude/settings.json         permissions, MCP opt-in (section 10)
  .gitignore                    .preview/  node_modules/
  .preview/                     runtime state: status.json, server.json (never commit)
  # A
  viewer/index.html             your viewer (served by `minirex preview`, with the viewer kit)
  <artifacts>/                  the files Claude writes
  # B / C
  package.json  vite.config.js  server.mjs  .mcp.json  public/ or src/
  vite-copilot.mjs              only with Vite: copied from `minirex assets` (section 8)
  # D
  plugin/                       a Claude Code plugin: .claude-plugin/plugin.json, .mcp.json,
                                server.mjs, the page, package.json
```

If Claude must also edit project files outside the app directory, allow it in
`.claude/settings.json`: `"permissions": {"additionalDirectories": [".."]}`. Never point at
files inside a minirex checkout or install by absolute path: use the `minirex` command.

## 6. `app.json`

```json
{
  "title": "Spec editor",
  "description": "One line shown on copilot's home page.",
  "agent": ["claude"],
  "preview": ["minirex", "preview"],
  "artifacts": {"dir": "specs", "ext": [".yaml", ".yml"]},
  "services": [{"name": "tickets", "run": ["bin/tkt", "serve"], "if": "bin/tkt"}],
  "setup": {"unless": "node_modules", "run": ["npm", "install", "--no-audit", "--no-fund"]},
  "plugins": ["plugin"],
  "channels": ["spec-review"],
  "empty": "Nothing to show yet. Ask Claude to create a spec."
}
```

| Field | Meaning |
|---|---|
| `title`, `description` | Shown in copilot's app list. |
| `agent` | Always `claude`. Extra Claude Code flags may follow, e.g. `["claude", "--model", "sonnet"]`. Copilot appends `--session-id` or `--resume`. |
| `plugins` | Optional list of Claude Code plugin folders, relative to the app directory, each with `.claude-plugin/plugin.json`. They load for this app's conversations only; nothing is installed. Like `channels`, this key doesn't depend on the agent: copilot turns it into the agent's own flags (`--plugin-dir <folder>` for Claude, the only agent for now). Any other agent is refused. |
| `channels` | Optional list of plugin names (the `name` in their `plugin.json`) whose MCP servers are channels (pattern D). Each must be one of `plugins`. Copilot adds `--dangerously-load-development-channels plugin:<name>@inline`. |
| `preview` | Optional command started once per app, in the app directory, with `PORT=0`. `["minirex", "preview"]` runs the same minirex as copilot (installed or not); `python3` is replaced by copilot's own Python. Omit it when Claude or the MCP server starts the server (B, C). |
| `services` | Optional list of more servers, each a tab named `name` (`^[a-z0-9][a-z0-9_-]{0,40}$`): `run` is the command, started like `preview` (and `bin/tkt`-style relative paths are relative to the app directory); `if` names a path that must exist for it to start. |
| `artifacts` | Only read by `minirex preview`: the directory and extensions it serves and watches. |
| `setup` | Optional `{"unless": <path>, "run": [argv]}`: runs `argv` in the app directory before Claude starts, whenever `<path>` doesn't exist. If the command fails, the browser shows its output. |
| `empty` | Optional text for the right pane before any port is open. |

## 7. Pattern A: files and a viewer

`"preview": ["minirex", "preview"]` runs minirex's preview server in the app directory. It serves:

| Route | Purpose |
|---|---|
| `GET api/state` | `{"files": [{name, mtime, size}]}` for the artifact files; the viewer kit polls it |
| `GET` / `PUT api/file?name=X` | read the file / save it back (only plain names with an allowed extension) |
| `POST api/status` | `{file, ok, error, warnings, info}`, merged into `.preview/status.json` |
| `GET files/<path>` | any file under the artifacts directory, read-only (images, CSV, modules) |
| `GET kit/<file>` | the viewer kit, from the minirex install (`import … from "./kit/kit.js"`) |
| anything else | `viewer/` first, then the artifacts directory |

Your viewer is a render function. The kit (`kit.js`) does the rest: one tab per file,
polling, following the most recent edit, the error panel, and reporting to `api/status`.

```html
<!doctype html>
<meta charset="utf-8">
<title>Spec viewer</title>
<script type="module">
  import { startViewer, escapeHtml } from "./kit/kit.js";

  const kit = startViewer({
    label: (name) => name.replace(/\.ya?ml$/, ""),
    empty: "No specs yet. Ask Claude to write one.",
    tools: [],                                   // extra header buttons, if any
    async render({ file, text, prevText, sameFile, stage }) {
      const spec = parse(text);                  // throw = red error panel + "ok": false for Claude
      stage.innerHTML = draw(spec);
      return {
        warnings: lint(spec),                    // problems Claude should fix: ["endpoint /x has no response"]
        info: { endpoints: spec.paths.length },  // facts Claude may need: counts, the current page…
      };
    },
  });

  // When the user's focus changes (a click, a page turn), tell Claude where they are:
  //   kit.update({ selected: "GET /users" });
</script>
```

Claude reads `.preview/status.json` after each edit:

```json
{ "orders.yaml": { "ok": true, "error": null, "checked": "2026-12-07T11:02:13",
                   "warnings": ["endpoint /refunds has no response"], "endpoints": 12, "selected": "GET /users" } }
```

Errors should say *where*: a line number, a slide number, a field name. Warnings are for
things that rendered but are probably wrong, like an overflowing slide or a field that
isn't in the data. `info` makes "this" and "here" mean something to Claude.

The status is only written while the page is open, so tell Claude to carry on if the file
is missing or stale (see the CLAUDE.md template). If the user can edit in the page, save
with `PUT api/file?name=X`, and tell Claude in CLAUDE.md to re-read a file before editing it.
`apps/excalidraw` does this. You don't have to use the kit, but keep the rest of the
contract: relative URLs and a status report.

## 8. Patterns B, C and D: your own server

### Requirements for any server shown in the pane

- Listen on `127.0.0.1` on a free port: honour `PORT` if it's set and non-zero, else port 0
  or a port you pick.
- Stay a descendant of Claude (B: Claude starts it as a background command; C and D: Claude
  Code starts it from an `.mcp.json`) or of the preview command.
- Serve everything from **one port**: page, API, WebSocket. Each extra port becomes another
  tab.
- Work under a path prefix. Relative URLs are enough for a hand-written page. A framework
  that emits absolute URLs needs its base path set to `/proxy/<port>/` before it starts,
  which means choosing the port first.
  - **Vite:** copy the plugin into the app, `cp "$(minirex assets)/vite-copilot.mjs" .`, and
    add `import copilot from "./vite-copilot.mjs"` and `plugins: [copilot()]`. It picks the port,
    sets `base`, makes HMR work through the proxy, and writes compile errors to
    `.preview/status.json`. It also writes the running server's pid and port to
    `.preview/server.json`.
  - **Others:** use the framework's base-path option (`basePath`, `--base`,
    `root_path`…), or read `X-Forwarded-Prefix`.
- Host and Origin checks are fine: through the proxy they say `127.0.0.1:<port>`. Read
  `X-Forwarded-Host` if you need the public name.
- Avoid cookies. If you need one, scope it with `Path=<X-Forwarded-Prefix>/`.

### B: a server Claude starts

Allow the start command in `.claude/settings.json` (`"Bash(npm run dev:*)"`), and tell
Claude in CLAUDE.md:

- start it once, **as a background command**, never with `&` or `nohup`;
- before starting, check `.preview/server.json`: if its `pid` is alive (`kill -0 <pid>`),
  another conversation already runs one;
- don't restart it for edits (hot reload does that); restart only after config or
  dependency changes;
- after an edit, `sleep 2` and read `.preview/status.json` for compile errors.

### C: the app's own MCP server

One Node process has two faces: MCP over stdio for Claude, and HTTP plus WebSocket for the
page. Claude Code starts it from `.mcp.json` when a conversation starts and closes its stdin
when the conversation ends. Because the process is Claude's child, minirex finds its port
and the page appears without any configuration.

`.mcp.json`:
```json
{ "mcpServers": { "myapp": { "command": "node", "args": ["server.mjs"] } } }
```

Rules for the server:

- **stdout is the protocol.** Redirect `console.log` to stderr on the first line.
- **Connect MCP first, then start the web server.** Claude is waiting for the handshake.
- **Exit when stdin closes** (and on SIGTERM), or orphaned copies pile up.
- **Several copies run at once** (one per live conversation), each with its own port and
  tab. Keep the state in a file, write it atomically (write `.tmp`, then rename), and watch
  it, so every copy and every page agrees. Keep that file in `.preview/`.
- **Validate everything the page sends.** It is input, like any API.

Skeleton (dependencies: `@modelcontextprotocol/sdk`, `zod`, `ws`). Tested as is: tool calls,
the page round trip and shutdown.

```js
// server.mjs — MCP over stdio for Claude; HTTP + WebSocket for the page.
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { WebSocketServer } from "ws";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { z } from "zod";

console.log = console.info = console.debug = (...a) => console.error(...a);   // stdout belongs to MCP

const ROOT = path.dirname(fileURLToPath(import.meta.url));
const PUBLIC = path.join(ROOT, "public");
const STATE = path.join(ROOT, ".preview", "state.json");

// ---- state: one copy of this server runs per live conversation, so the file is the truth
let state = { selection: null, message: null };
let lastWritten = "";
try { lastWritten = fs.readFileSync(STATE, "utf8"); state = JSON.parse(lastWritten); } catch {}
let wss = null;

function broadcast() {
  const msg = JSON.stringify({ type: "state", state });
  for (const c of wss?.clients ?? []) c.send(msg);
}
function save() {
  lastWritten = JSON.stringify(state, null, 2);
  fs.mkdirSync(path.dirname(STATE), { recursive: true });
  fs.writeFileSync(STATE + ".tmp", lastWritten);
  fs.renameSync(STATE + ".tmp", STATE);                     // atomic: readers never see half a file
  broadcast();
}
fs.watchFile(STATE, { interval: 500 }, () => {             // another copy changed it
  let text;
  try { text = fs.readFileSync(STATE, "utf8"); } catch { return; }
  if (text === lastWritten) return;
  try { state = JSON.parse(text); lastWritten = text; broadcast(); } catch {}
});

// ---- Claude's side
const mcp = new McpServer(
  { name: "myapp", version: "1.0.0" },
  { instructions: "The page in the user's right-hand pane shows <what>. Call get_selection whenever the user says 'this', 'these' or 'the selected one'." },
);
const reply = (obj) => ({ content: [{ type: "text", text: JSON.stringify(obj, null, 2) }] });

mcp.registerTool("get_selection", {
  title: "Get the selection",
  description: "What the user has selected in the page right now. Call it whenever the user refers to 'this' or 'the selected …'.",
  annotations: { readOnlyHint: true },
}, async () => reply({ selection: state.selection }));

mcp.registerTool("show_message", {
  title: "Show a message",
  description: "Show a short message (Markdown) in a panel on the page. An empty body removes it.",
  inputSchema: { title: z.string(), body: z.string() },
}, async ({ title, body }) => {
  state.message = body.trim() ? { title, body } : null;
  save();
  return reply({ shown: Boolean(state.message) });
});

await mcp.connect(new StdioServerTransport());             // first: Claude is waiting for the handshake

// ---- the page's side
const TYPES = { ".html": "text/html; charset=utf-8", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".json": "application/json" };
const server = http.createServer((req, res) => {
  let rel;
  try { rel = decodeURIComponent(new URL(req.url, "http://x").pathname).replace(/^\/+/, "") || "index.html"; }
  catch { res.writeHead(400).end(); return; }
  const file = path.join(PUBLIC, rel);
  if (!file.startsWith(PUBLIC + path.sep) || !fs.statSync(file, { throwIfNoEntry: false })?.isFile()) {
    res.writeHead(404).end("not found");
    return;
  }
  res.writeHead(200, { "Content-Type": TYPES[path.extname(file)] || "application/octet-stream", "Cache-Control": "no-store" });
  fs.createReadStream(file).pipe(res);
});
wss = new WebSocketServer({ server, path: "/ws" });
wss.on("connection", (ws) => {
  ws.send(JSON.stringify({ type: "state", state }));
  ws.on("message", (data) => {
    let m;
    try { m = JSON.parse(data); } catch { return; }
    if (m.type === "select") { state.selection = m.value ?? null; save(); }      // validate everything the page sends
    if (m.type === "dismiss") { state.message = null; save(); }
  });
});
server.listen(Number(process.env.PORT) || 0, "127.0.0.1", () => {
  console.error(`myapp: page on http://127.0.0.1:${server.address().port}/`);
});

// ---- exit with the conversation
const shutdown = () => { fs.unwatchFile(STATE); server.close(); process.exit(0); };
mcp.server.onclose = shutdown;
process.stdin.on("close", shutdown);
process.on("SIGTERM", shutdown);
```

The page side (`public/app.js`):

```js
// Relative URL: /proxy/<port>/ws inside copilot, /ws when opened directly.
const url = new URL("ws", location.href);
url.protocol = url.protocol.replace("http", "ws");
let ws;
function connect() {
  ws = new WebSocket(url);
  ws.onmessage = (e) => { const m = JSON.parse(e.data); if (m.type === "state") render(m.state); };
  ws.onclose = () => setTimeout(connect, 1000);            // the server restarts with each conversation
}
const send = (msg) => ws?.readyState === 1 && ws.send(JSON.stringify(msg));
connect();
```

If the page needs a build step or hot reload, run Vite inside the same process instead of
`http.createServer`. `apps/picker/server.mjs` does that: `createServer` from Vite with
`vite-copilot.mjs`, and Vite's HMR channel (`environments.client.hot`) as the WebSocket.

**Designing the tools.** The app decides what its tools are. There is no generic bridge.

- Name tools after what the user would say: `get_selected_rows`, `highlight_cells`,
  `show_result`. Avoid generic CRUD names.
- In each description, say *when* to call the tool ("whenever the user says 'these'…").
  Put the overall picture in the server's `instructions`.
- Mark read-only tools with `readOnlyHint`. Keep results small (a few KB of JSON).
- On bad input, return `isError: true` with a message that says how to fix it ("unknown
  ids: x (get_board lists the ids)").
- If something is really a file (a document, a dataset), keep it a file and let Claude edit
  it. Use tools for state that isn't a file and for actions in the page.

### D: a channel plugin

In C, Claude *pulls*: the user picks something, types "what about these?", and Claude calls a
tool. A **channel** *pushes*. The page sends an event, Claude Code drops it into the
conversation, and Claude acts on it even if nobody typed anything. Claude answers through
the server's own tools, so the conversation goes both ways. Channels are a Claude Code
research preview.

The server is a C-style MCP server with two additions, packaged as a **plugin** in a folder of
the app (`plugin/`) and listed in `app.json`:

```json
"plugins": ["plugin"],
"channels": ["review"]
```

```
plugin/
  .claude-plugin/plugin.json    {"name": "review", "channels": [{"server": "review"}], ...}
  .mcp.json                     {"mcpServers": {"review": {"command": "node",
                                   "args": ["${CLAUDE_PLUGIN_ROOT}/server.mjs"]}}}
  server.mjs  page/  package.json
```

Copilot starts Claude with `--plugin-dir <app>/plugin --dangerously-load-development-channels
plugin:review@inline`. `@inline` is Claude Code's name for a plugin loaded from a folder.
The server runs in the app directory; `CLAUDE_PLUGIN_ROOT` is the plugin folder. Install its
packages with `setup`: `{"unless": "plugin/node_modules", "run": ["npm", "install", "--prefix", "plugin"]}`.

```js
const mcp = new Server({ name: "review", version: "0.1.0" }, {
  capabilities: { experimental: { "claude/channel": {} },    // this makes it a channel
                  tools: {} },                                // and tools make it two-way
  instructions: 'Comments arrive as <channel kind="comment" comment_id="..." ...>. Act on them, ' +
                "then answer with the reply tool. The user reads the page, not the terminal.",
});
// The page posted a comment: tell Claude. Each meta key becomes an attribute of the tag.
await mcp.notification({ method: "notifications/claude/channel",
  params: { content: "> quoted text\n\nthe comment", meta: { kind: "comment", comment_id: "c3" } } });
```

Claude sees `<channel source="plugin:review:review" kind="comment" comment_id="c3">…</channel>`.
Events that arrive while Claude is busy wait, and arrive together at its next turn.

- **A channel event is a prompt.** Accept events only from your page. Refuse any request
  whose `Host` isn't your own `127.0.0.1:<port>` or `localhost:<port>`, and any request that
  carries a different `Origin`. Copilot's proxy checks its own token first, then sends your
  address. That blocks DNS rebinding and other sites' pages. Don't declare the
  permission-relay capability (`claude/channel/permission`): anyone who reaches the port could
  approve tool use.
- **Claude asks once per conversation.** Every time a conversation starts or resumes, Claude
  shows a "development channels" warning in the terminal. The user answers it by choosing
  *I am using this for local development*. Say so in `empty`.
- **Events are dropped silently** if Claude wasn't started with the channel (a plain
  `claude` in the folder), if the org blocks channels (Team and Enterprise admins must enable
  them), or with Bedrock or Vertex. The server can't tell. Keep what the user sent, in a file,
  and give Claude a tool to catch up (`list_comments`). Have the page say when an answer is
  overdue.
- **Say where the answer goes.** In the server's `instructions` and in CLAUDE.md, tell Claude
  that the user reads the page, not the terminal, and to reply with the tool.
- The plugin's tools are called `mcp__plugin_<plugin>_<server>__<tool>`. Allow them with
  `"mcp__plugin_review_review"`. A plugin's MCP server needs no `enabledMcpjsonServers`.

`apps/review` is the reference: comments on a Markdown doc, `reply` / `list_comments` /
`show_doc`, an SSE stream for the page, and threads kept in `.review/comments.json`.

## 9. Teaching Claude: `CLAUDE.md`

Claude only knows what CLAUDE.md, the MCP `instructions` and the tool descriptions tell it.
A template:

```markdown
# <App title>

You are running inside **minirex copilot**. The user sees this terminal on the left and
<what the right pane shows> on the right. Your job: <one sentence>.

## Where things live
- `<artifacts>/*.<ext>`: <one per …>. "This one" / "it" means the most recently changed file
  (`ls -t <artifacts> | head -1`) unless `.preview/status.json` says what the user has selected.
- `viewer/`, `app.json`: the app itself. Don't change them unless asked.

## Workflow
1. If the request is clear enough, just do it. Ask only when the intent is truly ambiguous.
2. After saving, check it rendered: `sleep 2; cat .preview/status.json`. If your file has
   `"ok": false`, fix it and check again; fix `warnings` that come from your change. If the
   file is missing or its `checked` time is older than your edit, the page isn't open: carry on.
3. Reply in a sentence or two. Don't paste the file into the chat; the user is looking at it.

## <Format> rules that avoid errors
- <the pitfalls of this format you discovered while building the viewer>
```

For pattern C, add a short section naming the tools and when to use them. Don't rely only
on tool descriptions.

**Optional: push context into every prompt.** If Claude keeps forgetting to check what the
user is looking at, have the page or server write a short `.preview/context.md` and add a
`UserPromptSubmit` hook. Its output is added to Claude's context on each prompt. Keep it to
a few lines, and use it only when pulling the context with a tool isn't reliable enough:

```json
"hooks": { "UserPromptSubmit": [ { "hooks": [ { "type": "command",
  "command": "cat \"$CLAUDE_PROJECT_DIR/.preview/context.md\" 2>/dev/null || true" } ] } ] }
```

## 10. `.claude/settings.json`

```json
{
  "enabledMcpjsonServers": ["myapp"],
  "permissions": {
    "defaultMode": "acceptEdits",
    "allow": ["mcp__myapp", "Bash(sleep:*)", "Bash(npm run dev:*)", "Bash(kill -0:*)"]
  }
}
```

- `enabledMcpjsonServers` approves your `.mcp.json` server without a prompt.
- `mcp__<server>` allows all its tools. A plugin's server is `mcp__plugin_<plugin>_<server>` (D).
- `acceptEdits` lets Claude write files without a prompt each time.
- Allow only the commands the workflow needs. Never allow `Bash(*)`.

The first time Claude starts in a new folder, it asks the user (in the left pane) to trust
it. That happens once.

## 11. Run and test

Without copilot, first:

- **A:** `cd copilot && PORT=0 minirex preview`, then open the printed URL.
  Write an artifact and watch it render; break it and check `.preview/status.json`.
- **B:** `npm run dev`, then open `.preview/server.json`'s `url`.
- **C:** in the app directory, `claude mcp list` should show `myapp: node server.mjs - ✔ Connected`.
  Script a round trip with the SDK's `Client` and `StdioClientTransport`: call each tool,
  connect to the page's WebSocket, check that page actions show up in tool results, and
  check that the process exits when the client closes.
  `npx @modelcontextprotocol/inspector node server.mjs` is the interactive version.
- **D:** `claude --plugin-dir ./plugin mcp list` should show `plugin:<name>:<server> … ✔ Connected`.
  Script the round trip as for C, reading the server's stdout for `notifications/claude/channel`.
  Then, for real: `claude --plugin-dir ./plugin --dangerously-load-development-channels plugin:<name>@inline`.
  The startup notice must say *Channels (experimental) messages from plugin:<name>@inline*.
  It also prints "plugin not installed" for a folder plugin; that's harmless.

Then in copilot:

1. Register the app (`minirex app add copilot --name <name>`, section 3). If copilot isn't
   running, start it with `minirex copilot`. Open `http://127.0.0.1:7777/app/<name>`, using
   the token URL copilot printed the first time.
2. `minirex ls` lists sessions with their ports. Your server's port must appear under the
   app's agent or preview session.
3. Ask Claude for a real task, end to end. Confirm the pane updates, and that Claude reacts
   to an error it caused and to something you did in the page.
4. Open a second conversation in the same app and check both stay in sync (C).

## 12. Pitfalls found building the reference apps

| Symptom | Cause | Fix |
|---|---|---|
| Blank page or 404s in the pane, but it works on `localhost` | root-relative URLs (`/app.js`, `/api`) | relative URLs, or a base path |
| No tab appears | server detached (`&`, `nohup`, docker), or bound to another host | background command, `127.0.0.1`, stay a child |
| MCP server "failed" / garbage in Claude's logs | something printed to stdout | redirect `console.log` to stderr |
| Two tabs disagree | two conversations, two server copies, in-memory state | state in a file, atomic write, watch it |
| Vite page blank | missing `vite-copilot.mjs` (Vite emits absolute URLs like `/@vite/client`) | add the plugin |
| Claude says "done" but it's broken | Claude can't see the pane | report errors and warnings in status.json and tell Claude to read it |
| Claude edits the wrong file for "this" | no context | `info` / `kit.update()` or a `get_selection` tool, mentioned in CLAUDE.md |
| Orphaned servers after conversations end | MCP server ignores stdin close | exit on stdin `close` and SIGTERM |
| A setup step hangs the first open | interactive installer | non-interactive flags; `setup` times out after 10 min |
| Channel events vanish (D) | Claude started without the channel flag, or the org blocks channels | open the app in copilot (or pass the flag); check the startup notice |
| Claude answers in the terminal, the page waits (D) | Claude doesn't know the user reads the page | say it in the server's `instructions` and CLAUDE.md |

## 13. Definition of done

- [ ] `app.json` with `title`, `description`, `agent: ["claude"]`; `empty` if nothing listens at first.
- [ ] Registered with `minirex app add`; nothing from minirex copied in except `vite-copilot.mjs` (Vite only).
- [ ] Every server binds `127.0.0.1`, uses a free port, serves on one port, and stays a child.
- [ ] Every page URL is relative (or uses a base path); the page works at `/proxy/<port>/` and directly.
- [ ] Errors, warnings and the user's focus reach Claude as text (status.json and/or tools).
- [ ] `CLAUDE.md` covers where things live, the check-after-edit loop, the format's pitfalls and the tools.
- [ ] `.claude/settings.json` approves exactly what the workflow needs; `.gitignore` has `.preview/`.
- [ ] No endpoint or tool runs arbitrary commands, and nothing reads or writes outside the app's own files.
- [ ] MCP server: no stdout logging, connects before serving, exits with stdin, survives two conversations.
- [ ] Channel (D): in `plugins` and `channels`; accepts only its own Host/Origin; keeps what the user sent and has a catch-up tool.
- [ ] Tested directly, then end to end in copilot with a real request.

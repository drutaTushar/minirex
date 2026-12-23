// Doc review: a Claude Code plugin whose MCP server is a two-way channel.
//
//   page ──POST api/comment, api/reply──► server.mjs ──notifications/claude/channel──► Claude
//   page ◄──────────── api/events (SSE)── server.mjs ◄──tools: reply, show_doc…─────── Claude
//
// Claude Code starts this process from the plugin's .mcp.json, in the project directory, as its
// own child, so minirex sees the port and copilot shows the page. The comments are this
// process's business: copilot and minirex know nothing about them. Without copilot, from the
// project directory:
//
//   claude --plugin-dir ./plugin --dangerously-load-development-channels plugin:review@inline
//
// A channel event is a prompt: whoever can send one can tell Claude what to do. So the page's
// endpoints answer only requests addressed to this server by its own local address, which the
// page passes (directly, or through copilot's proxy, which checks its own token first) and a
// web page from anywhere else doesn't (see local()).

import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { Server } from "@modelcontextprotocol/sdk/server/index.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { CallToolRequestSchema, ListToolsRequestSchema } from "@modelcontextprotocol/sdk/types.js";
import MarkdownIt from "markdown-it";

// stdout carries MCP messages; anything else printed there would corrupt the stream.
console.log = console.info = console.debug = (...args) => console.error(...args);

const ROOT = path.dirname(fileURLToPath(import.meta.url));            // the plugin
const PROJECT = process.env.CLAUDE_PROJECT_DIR || process.cwd();      // where Claude runs
const DOCS = path.resolve(PROJECT, process.env.REVIEW_DOCS || "docs");
const STATE = path.resolve(PROJECT, process.env.REVIEW_STATE || ".review/comments.json");
const PAGE = path.join(ROOT, "page");
const MAX_TEXT = 4000, MAX_QUOTE = 2000;

// The page's live updates: every open api/events stream gets each event.
const clients = new Set();
function broadcast(event) {
  const data = `data: ${JSON.stringify(event)}\n\n`;
  for (const res of clients) res.write(data);
}

// ------------------------------------------------------------------------------- the docs
const isDoc = (name) => /\.(md|markdown)$/i.test(name);

function listDocs() {
  const out = [];
  const walk = (dir, rel, depth) => {
    let entries = [];
    try { entries = fs.readdirSync(dir, { withFileTypes: true }); } catch { return; }
    for (const e of entries) {
      if (e.name.startsWith(".") || e.name === "node_modules") continue;
      const name = rel ? `${rel}/${e.name}` : e.name;
      if (e.isDirectory() && depth < 3) walk(path.join(dir, e.name), name, depth + 1);
      else if (e.isFile() && isDoc(e.name)) out.push({ name, mtime: fs.statSync(path.join(dir, e.name)).mtimeMs });
    }
  };
  walk(DOCS, "", 0);
  return out.sort((a, b) => a.name.localeCompare(b.name));
}

/** A path under docs/ from the page or Claude ("sample.md", "docs/sample.md"), or null. */
function underDocs(name, { doc = true } = {}) {
  if (typeof name !== "string" || !name) return null;
  const rel = name.replace(/^\.?\/?docs\//, "");
  if (rel.split("/").some((part) => !part || part.startsWith("."))) return null;
  const file = path.resolve(DOCS, rel);
  if (!file.startsWith(DOCS + path.sep) || (doc && !isDoc(file))) return null;
  try { return fs.statSync(file).isFile() ? { rel, file } : null; } catch { return null; }
}

const displayPath = (rel) => path.relative(PROJECT, path.join(DOCS, rel)).split(path.sep).join("/");

// Raw HTML is off: the page runs on copilot's origin, so a doc must not be able to put a script
// there. markdown-it also refuses javascript: links. Every block carries data-l="first-last",
// its source lines, so a selection in the page maps back to lines of the file.
const md = new MarkdownIt({ html: false, linkify: true });
md.core.ruler.push("source_lines", (state) => {
  const lines = state.src.split("\n");
  for (const t of state.tokens) {
    if (!t.map || t.nesting < 0 || t.type === "inline") continue;
    let [first, end] = t.map;
    while (end > first + 1 && !lines[end - 1].trim()) end--;          // a list item's map takes the blank line after it
    t.attrSet("data-l", `${first + 1}-${end}`);
  }
});
const renderDefault = (tokens, i, opts, _env, self) => self.renderToken(tokens, i, opts);
const linkOpen = md.renderer.rules.link_open || renderDefault;
md.renderer.rules.link_open = (tokens, i, opts, env, self) => {
  if (!(tokens[i].attrGet("href") || "").startsWith("#")) {             // the pane is a frame: open links outside it
    tokens[i].attrSet("target", "_blank");
    tokens[i].attrSet("rel", "noopener noreferrer");
  }
  return linkOpen(tokens, i, opts, env, self);
};
const image = md.renderer.rules.image;
md.renderer.rules.image = (tokens, i, opts, env, self) => {
  const src = tokens[i].attrGet("src") || "";
  if (src && !/^([a-z][a-z0-9+.-]*:|\/|#)/i.test(src))                   // relative to the doc: served from files/
    tokens[i].attrSet("src", "files/" + path.posix.normalize(path.posix.join(path.posix.dirname(env.name), src)));
  return image(tokens, i, opts, env, self);
};

function renderDoc(rel, file) {
  const text = fs.readFileSync(file, "utf8");
  return { name: rel, path: displayPath(rel), mtime: fs.statSync(file).mtimeMs, html: md.render(text, { name: rel }) };
}

// --------------------------------------------------------------------------- the threads
// One thread per comment: {id, file, lines, quote, status: open|resolved, waiting, messages}.
// Saved in .review/comments.json, so they survive restarts and other conversations (each runs
// its own copy of this server) see them.
let store = load();
let lastWritten = "";

function load() {
  try {
    const s = JSON.parse(fs.readFileSync(STATE, "utf8"));
    if (Array.isArray(s.comments)) return { next: Number(s.next) || s.comments.length + 1, comments: s.comments };
  } catch {}
  return { next: 1, comments: [] };
}

function save() {
  lastWritten = JSON.stringify(store, null, 2) + "\n";
  fs.mkdirSync(path.dirname(STATE), { recursive: true });
  fs.writeFileSync(STATE + ".tmp", lastWritten);
  fs.renameSync(STATE + ".tmp", STATE);
  broadcast({ type: "comments", comments: store.comments });
}

fs.watchFile(STATE, { interval: 700 }, () => {
  let text;
  try { text = fs.readFileSync(STATE, "utf8"); } catch { return; }
  if (text === lastWritten) return;
  lastWritten = text;
  store = load();
  broadcast({ type: "comments", comments: store.comments });
});

const byId = (id) => store.comments.find((c) => c.id === id);
const clip = (s, n) => (s.length > n ? s.slice(0, n - 1) + "…" : s);

// ------------------------------------------------------------------- MCP: Claude's side
const mcp = new Server(
  { name: "review", version: "0.1.0" },
  {
    capabilities: {
      experimental: { "claude/channel": {} },   // this key makes it a channel: Claude Code listens for our events
      tools: {},                                // and the tools are how Claude answers: a two-way channel
    },
    instructions: [
      "The user reviews Markdown docs in a browser page and comments on them there, the way they would on a pull request.",
      'Each comment arrives as <channel kind="comment" comment_id="..." file="docs/x.md" lines="a-b">: the text they selected, quoted with "> ", then their comment.',
      'kind="reply" is the user answering in an existing thread. Act on it, usually by editing the file,',
      "then answer with the reply tool and that comment_id, in a sentence or two; pass resolve: true once it's dealt with.",
      "To ask a question first, reply without resolving; the answer comes back as a kind=\"reply\" event.",
      "The user reads the page, not the terminal: anything they should see must go through reply.",
      "Comments sent while you weren't running aren't delivered: list_comments shows the open ones.",
    ].join(" "),
  },
);

/** Tell Claude: the event becomes <channel source="plugin:review:review" kind=… …>content</channel>. */
function tell(kind, c, text) {
  const quote = kind === "comment" && c.quote ? c.quote.split("\n").map((l) => "> " + l).join("\n") + "\n\n" : "";
  return mcp.notification({
    method: "notifications/claude/channel",
    params: { content: quote + text, meta: { kind, comment_id: c.id, file: displayPath(c.file), lines: c.lines } },
  });
}

const TOOLS = [
  {
    name: "reply",
    description: "Answer a review comment in its thread on the user's page: what you changed, or a question. resolve: true marks the thread done.",
    inputSchema: {
      type: "object",
      properties: {
        comment_id: { type: "string", description: "The comment_id from the <channel> tag, e.g. c3" },
        text: { type: "string", description: "Plain text, a sentence or two" },
        resolve: { type: "boolean", description: "True once the comment is dealt with" },
      },
      required: ["comment_id", "text"],
    },
  },
  {
    name: "list_comments",
    description: "The review threads (open ones unless status is \"all\"): the file, lines, quoted text and every message.",
    inputSchema: { type: "object", properties: { status: { type: "string", enum: ["open", "all"] } } },
    annotations: { readOnlyHint: true },
  },
  {
    name: "show_doc",
    description: "Open a doc in the user's page, e.g. one you just created, optionally scrolled to lines \"a-b\".",
    inputSchema: {
      type: "object",
      properties: { file: { type: "string", description: "Path under docs/, e.g. docs/plan.md" }, lines: { type: "string" } },
      required: ["file"],
    },
  },
];

const text = (s) => ({ content: [{ type: "text", text: s }] });
const fail = (s) => ({ isError: true, ...text(s) });

mcp.setRequestHandler(ListToolsRequestSchema, async () => ({ tools: TOOLS }));
mcp.setRequestHandler(CallToolRequestSchema, async (req) => {
  const args = req.params.arguments || {};
  if (req.params.name === "reply") {
    store = load();
    const c = byId(args.comment_id);
    if (!c) return fail(`no comment ${JSON.stringify(args.comment_id)}; open ones: ${store.comments.filter((x) => x.status === "open").map((x) => x.id).join(", ") || "none"}`);
    if (typeof args.text !== "string" || !args.text.trim()) return fail("text is empty");
    c.messages.push({ from: "claude", text: clip(args.text.trim(), MAX_TEXT), ts: Date.now() });
    c.waiting = false;
    if (args.resolve === true) c.status = "resolved";
    save();
    return text(`sent to the page${args.resolve === true ? "; thread resolved" : ""}`);
  }
  if (req.params.name === "list_comments") {
    store = load();
    const pick = store.comments.filter((c) => args.status === "all" || c.status === "open");
    return text(JSON.stringify(pick.map((c) => ({ ...c, file: displayPath(c.file) })), null, 2));
  }
  if (req.params.name === "show_doc") {
    const doc = underDocs(args.file);
    if (!doc) return fail(`no doc ${JSON.stringify(args.file)} under docs/; docs: ${listDocs().map((d) => d.name).join(", ") || "none"}`);
    const lines = /^\d+-\d+$/.test(args.lines || "") ? args.lines : null;
    broadcast({ type: "show", name: doc.rel, lines });
    return text(clients.size ? "shown" : "no page is open right now");
  }
  return fail(`unknown tool ${req.params.name}`);
});

await mcp.connect(new StdioServerTransport());   // first: Claude Code is waiting for the handshake

// ------------------------------------------------------------------- HTTP: the page's side
setInterval(() => { for (const res of clients) res.write(": ping\n\n"); }, 20000).unref();

let port = 0;
/** Only requests addressed to this server by its own local address: no DNS rebinding (Host), no
 *  other web page (Origin; copilot's proxy puts ours there once it has checked its token). */
function local(req) {
  const self = [`127.0.0.1:${port}`, `localhost:${port}`];
  const origin = req.headers.origin;
  return self.includes(req.headers.host) && (origin === undefined || self.some((h) => origin === `http://${h}`));
}

const PAGE_FILES = { "/": ["index.html", "text/html"], "/review.js": ["review.js", "text/javascript"], "/review.css": ["review.css", "text/css"] };
const TYPES = { ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml" };
const PAGE_CSP = "default-src 'self'; img-src 'self' data: https:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'self'";

function send(res, status, body, type = "application/json", headers = {}) {
  const data = typeof body === "string" || Buffer.isBuffer(body) ? body : JSON.stringify(body);
  res.writeHead(status, { "Content-Type": type + (type.startsWith("text/") || type === "application/json" ? "; charset=utf-8" : ""),
                          "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", ...headers });
  res.end(data);
}

async function readJson(req) {
  if (!/^application\/json\b/.test(req.headers["content-type"] || "")) throw new Error("expected application/json");
  let body = "";
  for await (const chunk of req) {
    body += chunk;
    if (body.length > 64 * 1024) throw new Error("too large");
  }
  return JSON.parse(body || "{}");
}

async function handle(req, res) {
  if (!local(req)) return send(res, 403, { error: "forbidden" });
  const url = new URL(req.url, "http://x");
  const p = url.pathname;

  if (req.method === "GET") {
    if (PAGE_FILES[p]) {
      const [file, type] = PAGE_FILES[p];
      return send(res, 200, fs.readFileSync(path.join(PAGE, file)), type, { "Content-Security-Policy": PAGE_CSP });
    }
    if (p === "/api/state") return send(res, 200, { docs: listDocs(), comments: store.comments, docsDir: displayPath("") || "docs" });
    if (p === "/api/doc") {
      const doc = underDocs(url.searchParams.get("name"));
      return doc ? send(res, 200, renderDoc(doc.rel, doc.file)) : send(res, 404, { error: "no such doc" });
    }
    if (p === "/api/events") {
      res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store", "X-Accel-Buffering": "no" });
      res.write(": hello\n\n");
      clients.add(res);
      req.on("close", () => clients.delete(res));
      return;
    }
    if (p.startsWith("/files/")) {                 // images next to the docs; never a page of their own
      const f = underDocs(decodeURIComponent(p.slice(7)), { doc: false });
      const type = f && TYPES[path.extname(f.file).toLowerCase()];
      if (!type) return send(res, 404, { error: "not found" });
      return send(res, 200, fs.readFileSync(f.file), type, { "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; sandbox" });
    }
    return send(res, 404, { error: "not found" });
  }

  if (req.method !== "POST") return send(res, 405, { error: "GET or POST" });
  let body;
  try { body = await readJson(req); } catch (e) { return send(res, 400, { error: String(e.message || e) }); }
  const say = typeof body.text === "string" ? body.text.trim() : "";
  if (p === "/api/comment") {
    const doc = underDocs(body.file);
    if (!doc) return send(res, 400, { error: "no such doc" });
    if (!say) return send(res, 400, { error: "the comment is empty" });
    store = load();
    const c = {
      id: `c${store.next++}`, file: doc.rel,
      lines: /^\d+-\d+$/.test(body.lines || "") ? body.lines : "1-1",
      quote: clip(typeof body.quote === "string" ? body.quote.trim() : "", MAX_QUOTE),
      status: "open", waiting: true, created: Date.now(),
      messages: [{ from: "you", text: clip(say, MAX_TEXT), ts: Date.now() }],
    };
    store.comments.push(c);
    save();
    await tell("comment", c, c.messages[0].text);
    return send(res, 200, { ok: true, comment: c });
  }
  if (p === "/api/reply" || p === "/api/resolve") {
    store = load();
    const c = byId(body.comment_id);
    if (!c) return send(res, 404, { error: "no such comment" });
    if (p === "/api/resolve") {                    // the user closes or reopens a thread: Claude needn't hear of it
      c.status = body.resolved === false ? "open" : "resolved";
      save();
      return send(res, 200, { ok: true });
    }
    if (!say) return send(res, 400, { error: "the reply is empty" });
    c.messages.push({ from: "you", text: clip(say, MAX_TEXT), ts: Date.now() });
    c.status = "open";
    c.waiting = true;
    save();
    await tell("reply", c, say);
    return send(res, 200, { ok: true });
  }
  return send(res, 404, { error: "not found" });
}

const web = http.createServer((req, res) => {
  handle(req, res).catch((e) => { console.error("review:", e); if (!res.headersSent) send(res, 500, { error: "internal error" }); });
});
await new Promise((ok) => web.listen(Number(process.env.REVIEW_PORT) || 0, "127.0.0.1", ok));   // 0: any free port
port = web.address().port;
console.error(`review: page at http://127.0.0.1:${port}/ (docs: ${DOCS})`);

// The page re-renders a doc when it changes: Claude's edits show up as they land.
let docsTimer = null;
try {
  fs.mkdirSync(DOCS, { recursive: true });
  fs.watch(DOCS, { recursive: true }, () => {
    clearTimeout(docsTimer);
    docsTimer = setTimeout(() => broadcast({ type: "docs", docs: listDocs() }), 120);
  });
} catch (e) {
  console.error(`review: not watching ${DOCS}: ${e.message}`);
}

// Claude closes our stdin when the conversation ends: shut the page down with it.
let closing = false;
function shutdown() {
  if (closing) return;
  closing = true;
  fs.unwatchFile(STATE);
  for (const res of clients) res.end();
  web.close();
  process.exit(0);
}
mcp.onclose = shutdown;
process.stdin.on("close", shutdown);
process.on("SIGTERM", shutdown);
process.on("SIGINT", shutdown);

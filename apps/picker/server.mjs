// Picker: one process, two faces.
//
//   claude ──stdio (MCP)──► server.mjs ◄──Vite's WebSocket──► the page in copilot's right pane
//
// Claude Code starts this process from .mcp.json when a conversation starts, so it is a child
// of `claude`: minirex sees the port Vite listens on and copilot shows the page, no setup.
// The board lives here, in memory (saved to .preview/picker.json so it survives restarts);
// the browser changes it over Vite's HMR WebSocket and Claude changes it through MCP tools.
// The tools are this app's own: copilot and minirex know nothing about them.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createServer } from "vite";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { z } from "zod";

// stdout carries MCP messages; anything else printed there would corrupt the stream.
console.log = console.info = console.debug = (...args) => console.error(...args);

const ROOT = path.dirname(fileURLToPath(import.meta.url));
const STATE = process.env.PICKER_STATE || path.join(ROOT, ".preview", "picker.json");   // tests point this elsewhere
const SEED = path.join(ROOT, "seed.json");

// ---------------------------------------------------------------------------- the board
const slug = (s) => String(s).toLowerCase().normalize("NFKD").replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "") || "item";

function normalize(raw) {
  const seen = new Set();
  const items = [];
  for (const it of raw.items || []) {
    if (!it || !it.label) continue;
    let id = slug(it.id || it.label), n = 2;
    while (seen.has(id)) id = `${slug(it.id || it.label)}-${n++}`;
    seen.add(id);
    items.push({ id, label: String(it.label), ...(it.emoji && { emoji: String(it.emoji) }), ...(it.group && { group: String(it.group) }), ...(it.note && { note: String(it.note) }) });
  }
  const picked = [...new Set((raw.picked || []).filter((id) => seen.has(id)))];
  return { title: raw.title || "Picker", items, picked, message: raw.message || null, updated: raw.updated || null };
}

function load() {
  for (const file of [STATE, SEED]) {
    try { return normalize(JSON.parse(fs.readFileSync(file, "utf8"))); } catch {}
  }
  return normalize({});
}

let state = load();
let lastWritten = "";
let hot = null;                       // Vite's WebSocket channel, once the dev server is up

function broadcast() { if (hot) hot.send("picker:state", state); }

function save() {
  state.updated = new Date().toISOString();
  lastWritten = JSON.stringify(state, null, 2) + "\n";
  fs.mkdirSync(path.dirname(STATE), { recursive: true });
  fs.writeFileSync(STATE + ".tmp", lastWritten);
  fs.renameSync(STATE + ".tmp", STATE);
  broadcast();
}

// Another conversation runs its own copy of this server; follow its changes through the file.
fs.watchFile(STATE, { interval: 700 }, () => {
  let text;
  try { text = fs.readFileSync(STATE, "utf8"); } catch { return; }
  if (text === lastWritten) return;
  try { state = normalize(JSON.parse(text)); lastWritten = text; broadcast(); } catch {}
});

const byId = (id) => state.items.find((it) => it.id === id);
const pickedItems = () => state.picked.map(byId).filter(Boolean);

// ------------------------------------------------------------------------- MCP: Claude's side
const mcp = new McpServer(
  { name: "picker", version: "1.0.0" },
  { instructions: "The Picker page in the user's right-hand pane shows a board of items the user can pick (select). Use get_picked_items whenever the user refers to their picks or selection. Use the other tools to change the board or show the user a result." },
);

const reply = (obj) => ({ content: [{ type: "text", text: JSON.stringify(obj, null, 2) }] });
const summary = () => ({ title: state.title, items: state.items.length, picked: state.picked.length, message: state.message ? state.message.title : null });

const Item = z.object({
  id: z.string().optional().describe("Stable id; derived from the label if omitted"),
  label: z.string().describe("Short name shown on the card"),
  emoji: z.string().optional().describe("One emoji shown on the card"),
  group: z.string().optional().describe("Section heading the card is listed under"),
  note: z.string().optional().describe("One short line under the label"),
});

mcp.registerTool("get_picked_items", {
  title: "Get picked items",
  description: "The items the user has currently picked in the Picker (right-hand pane), in the order they picked them. Call this whenever the user mentions their picks or selection: 'these', 'what I picked', 'the ones I chose'.",
  annotations: { readOnlyHint: true },
}, async () => reply({ board: state.title, picked: pickedItems(), picked_count: state.picked.length, total_items: state.items.length, updated: state.updated }));

mcp.registerTool("get_board", {
  title: "Get the whole board",
  description: "Every item on the Picker board, each with `picked: true|false`, plus the board title and any message being shown.",
  annotations: { readOnlyHint: true },
}, async () => reply({ title: state.title, items: state.items.map((it) => ({ ...it, picked: state.picked.includes(it.id) })), message: state.message }));

mcp.registerTool("set_board", {
  title: "Replace the board",
  description: "Replace all items on the board (and optionally its title). Picks are kept for items whose id is still present unless keep_picks is false.",
  inputSchema: { title: z.string().optional(), items: z.array(Item).min(1), keep_picks: z.boolean().optional() },
}, async ({ title, items, keep_picks = true }) => {
  state = normalize({ ...state, title: title || state.title, items, picked: keep_picks ? state.picked : [] });
  save();
  return reply(summary());
});

mcp.registerTool("add_items", {
  title: "Add items",
  description: "Add items to the end of the board.",
  inputSchema: { items: z.array(Item).min(1) },
}, async ({ items }) => {
  state = normalize({ ...state, items: [...state.items, ...items] });
  save();
  return reply(summary());
});

mcp.registerTool("remove_items", {
  title: "Remove items",
  description: "Remove items from the board by id.",
  inputSchema: { ids: z.array(z.string()).min(1) },
}, async ({ ids }) => {
  state = normalize({ ...state, items: state.items.filter((it) => !ids.includes(it.id)) });
  save();
  return reply(summary());
});

mcp.registerTool("set_picks", {
  title: "Change the picks",
  description: "Pick or unpick items for the user, by id. mode: replace (the default; exactly these are picked), add, or remove.",
  inputSchema: { ids: z.array(z.string()), mode: z.enum(["replace", "add", "remove"]).optional() },
}, async ({ ids, mode = "replace" }) => {
  const unknown = ids.filter((id) => !byId(id));
  if (unknown.length) return { isError: true, content: [{ type: "text", text: `unknown ids: ${unknown.join(", ")} (get_board lists the ids)` }] };
  if (mode === "replace") state.picked = [...new Set(ids)];
  else if (mode === "add") state.picked = [...new Set([...state.picked, ...ids])];
  else state.picked = state.picked.filter((id) => !ids.includes(id));
  save();
  return reply({ picked: pickedItems().map((it) => it.label) });
});

mcp.registerTool("show_message", {
  title: "Show a message",
  description: "Show a panel on the Picker page with a title and a body: a recipe, a summary, a comparison of the picks. The body supports light Markdown: paragraphs, '- ' lists, '1. ' lists, '## ' headings, **bold**, *italic*, `code`. An empty body removes the panel.",
  inputSchema: { title: z.string(), body: z.string() },
}, async ({ title, body }) => {
  state.message = body.trim() ? { title, body } : null;
  save();
  return reply(summary());
});

const transport = new StdioServerTransport();
await mcp.connect(transport);

// ------------------------------------------------------------------- Vite: the browser's side
const vite = await createServer({ root: ROOT, configFile: path.join(ROOT, "vite.config.js"), clearScreen: false, logLevel: "warn" });
await vite.listen();
hot = vite.environments.client.hot;
hot.on("picker:hello", (_data, client) => client.send("picker:state", state));
hot.on("picker:toggle", ({ id } = {}) => {
  if (!byId(id)) return;
  state.picked = state.picked.includes(id) ? state.picked.filter((p) => p !== id) : [...state.picked, id];
  save();
});
hot.on("picker:clear", () => { state.picked = []; save(); });
hot.on("picker:dismiss", () => { state.message = null; save(); });
console.error(`picker: page at ${vite.resolvedUrls?.local?.[0] || "(unknown)"}`);

// Claude closes our stdin when the conversation ends: shut the page down with it.
let closing = false;
async function shutdown() {
  if (closing) return;
  closing = true;
  fs.unwatchFile(STATE);
  await vite.close().catch(() => {});
  process.exit(0);
}
mcp.server.onclose = shutdown;
process.stdin.on("close", shutdown);
process.on("SIGTERM", shutdown);
process.on("SIGINT", shutdown);
